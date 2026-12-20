package server

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liuhuo23/queqiao/internal/store"
)

const maxHTTPHead = 32 * 1024

type tcpTunnel struct {
	rule store.Rule
	ln   net.Listener
}

const (
	// maxConnsPerRule 单条映射的并发连接上限。
	maxConnsPerRule = 256
	// maxConnsPerIP 单个来源 IP 的并发连接上限。
	maxConnsPerIP = 64
)

// connLimiter 按来源 IP 限制并发连接数。
type connLimiter struct {
	mu    sync.Mutex
	perIP map[string]int
}

func newConnLimiter() *connLimiter { return &connLimiter{perIP: map[string]int{}} }

func (l *connLimiter) acquire(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.perIP[ip] >= maxConnsPerIP {
		return false
	}
	l.perIP[ip]++
	return true
}

func (l *connLimiter) release(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.perIP[ip] - 1
	if n <= 0 {
		delete(l.perIP, ip)
		return
	}
	l.perIP[ip] = n
}

// tunnelManager 负责公网监听的生命周期：规则 + 设备在线状态 -> 监听器。
type tunnelManager struct {
	srv      *Server
	mu       sync.Mutex
	tcp      map[string]*tcpTunnel
	httpLn   net.Listener
	httpAddr string
	closed   bool

	counters sync.Map // ruleID -> *counters
	errs     sync.Map // ruleID -> string
	health   sync.Map // ruleID -> ruleHealth

	limiter *connLimiter
	httpErr string
}

func newTunnelManager(s *Server) *tunnelManager {
	return &tunnelManager{srv: s, tcp: map[string]*tcpTunnel{}, limiter: newConnLimiter()}
}

// HTTPError 返回 HTTP 域名映射监听器的最近错误（供管理台展示）。
func (t *tunnelManager) HTTPError() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.httpErr
}

func (t *tunnelManager) counterFor(ruleID string) *counters {
	if v, ok := t.counters.Load(ruleID); ok {
		return v.(*counters)
	}
	c := &counters{}
	actual, _ := t.counters.LoadOrStore(ruleID, c)
	return actual.(*counters)
}

func (t *tunnelManager) ruleStats(ruleID string) (in, out, cur, total int64) {
	if v, ok := t.counters.Load(ruleID); ok {
		return v.(*counters).snapshot()
	}
	return 0, 0, 0, 0
}

func (t *tunnelManager) setRuleError(ruleID, msg string) {
	if msg == "" {
		t.errs.Delete(ruleID)
		return
	}
	t.errs.Store(ruleID, msg)
}

func (t *tunnelManager) ruleError(ruleID string) string {
	if v, ok := t.errs.Load(ruleID); ok {
		return v.(string)
	}
	return ""
}

// reconcileAll 按当前规则与在线状态重建监听（幂等）。
func (t *tunnelManager) reconcileAll() {
	settings := t.srv.store.Settings()
	rules := t.srv.store.ListRules("")
	online := t.srv.sessions.onlineIDs()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}

	desired := make(map[string]store.Rule)
	existing := make(map[string]bool)
	for _, r := range rules {
		existing[r.ID] = true
		if r.Proto == store.ProtoTCP && r.Enabled && online[r.DeviceID] {
			desired[r.ID] = r
		}
	}

	// 关闭不再需要的监听。
	for id, tun := range t.tcp {
		r, keep := desired[id]
		if !keep || tun.rule.RemotePort != r.RemotePort {
			_ = tun.ln.Close()
			delete(t.tcp, id)
			t.srv.log.Info("公网端口已关闭", "rule_id", id, "port", tun.rule.RemotePort)
		}
	}

	// 创建缺失的监听。
	for id, r := range desired {
		if _, ok := t.tcp[id]; ok {
			continue
		}
		addr := net.JoinHostPort(t.srv.cfg.PublicBindAddr, strconv.Itoa(r.RemotePort))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.setRuleError(id, fmt.Sprintf("公网端口 %d 监听失败：%v", r.RemotePort, err))
			t.srv.log.Warn("公网端口监听失败", "rule_id", id, "port", r.RemotePort, "err", err)
			continue
		}
		t.setRuleError(id, "")
		tun := &tcpTunnel{rule: r, ln: ln}
		t.tcp[id] = tun
		go t.acceptTCP(tun)
		t.srv.log.Info("公网端口已监听", "rule_id", id, "port", r.RemotePort, "device_id", r.DeviceID)
	}

	// 清理已删除规则的历史错误与健康状态。
	t.errs.Range(func(k, _ any) bool {
		if !existing[k.(string)] {
			t.errs.Delete(k)
		}
		return true
	})
	t.health.Range(func(k, _ any) bool {
		if !existing[k.(string)] {
			t.health.Delete(k)
		}
		return true
	})

	t.reconcileHTTPLocked(settings)
}

// reconcileDevice 在设备上线/下线时重建监听。
func (t *tunnelManager) reconcileDevice(deviceID string) {
	t.reconcileAll()
}

func (t *tunnelManager) acceptTCP(tun *tcpTunnel) {
	for {
		c, err := tun.ln.Accept()
		if err != nil {
			return
		}
		go t.handlePublicConn(tun.rule.ID, c, c, nil)
	}
}

// handlePublicConn 处理一条公网连接：查规则/会话 -> 交给 session 打通数据流。
func (t *tunnelManager) handlePublicConn(ruleID string, pub net.Conn, inbound io.Reader, preface []byte) {
	rule, ok := t.srv.store.GetRule(ruleID)
	if !ok || !rule.Enabled {
		_ = pub.Close()
		return
	}
	sess := t.srv.sessions.get(rule.DeviceID)
	if sess == nil {
		_ = pub.Close()
		return
	}
	cnt := t.counterFor(ruleID)
	if cnt.connsCurrent.Load() >= maxConnsPerRule {
		_ = pub.Close()
		t.srv.log.Warn("单条映射并发连接数达到上限，拒绝新连接", "rule_id", ruleID, "limit", maxConnsPerRule)
		return
	}
	clientIP := remoteHost(pub)
	if !t.limiter.acquire(clientIP) {
		_ = pub.Close()
		t.srv.log.Warn("单 IP 并发连接数达到上限，拒绝新连接", "ip", clientIP, "limit", maxConnsPerIP)
		return
	}
	defer t.limiter.release(clientIP)

	cnt.connsCurrent.Add(1)
	cnt.connsTotal.Add(1)
	t.srv.stats.connsCurrent.Add(1)
	t.srv.stats.connsTotal.Add(1)
	defer func() {
		cnt.connsCurrent.Add(-1)
		t.srv.stats.connsCurrent.Add(-1)
	}()

	traffic := t.srv.store.Settings().TrafficStatsEnabled
	sess.serveData(rule, pub, inbound, preface, cnt, traffic)
}

// ---------------- HTTP 域名映射 ----------------

func (t *tunnelManager) reconcileHTTPLocked(settings store.Settings) {
	if settings.HTTPAddr == "" {
		if t.httpLn != nil {
			_ = t.httpLn.Close()
			t.httpLn = nil
			t.httpAddr = ""
			t.httpErr = ""
			t.srv.log.Info("HTTP 域名映射监听已关闭")
		}
		return
	}
	if t.httpLn != nil && t.httpAddr == settings.HTTPAddr {
		return
	}
	if t.httpLn != nil {
		_ = t.httpLn.Close()
		t.httpLn = nil
	}
	ln, err := net.Listen("tcp", settings.HTTPAddr)
	if err != nil {
		t.httpErr = fmt.Sprintf("HTTP 监听 %s 失败：%v", settings.HTTPAddr, err)
		t.srv.log.Warn("HTTP 域名映射监听失败", "addr", settings.HTTPAddr, "err", err)
		return
	}
	t.httpErr = ""
	t.httpLn = ln
	t.httpAddr = settings.HTTPAddr
	go t.acceptHTTP(ln)
	t.srv.log.Info("HTTP 域名映射已监听", "addr", settings.HTTPAddr)
}

func (t *tunnelManager) acceptHTTP(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go t.handleHTTPConn(c)
	}
}

func (t *tunnelManager) handleHTTPConn(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReaderSize(c, 4096)
	first, err := br.Peek(1)
	if err != nil {
		_ = c.Close()
		return
	}
	if first[0] == 0x16 {
		preface, sni, err := readTLSClientHello(br, 64*1024)
		if err != nil {
			writeHTTPError(c, 400, "bad TLS ClientHello")
			_ = c.Close()
			return
		}
		rule, ok := t.findTLSRule(sni)
		if !ok {
			writeHTTPError(c, 404, "no matching tunnel for SNI "+sni)
			_ = c.Close()
			return
		}
		_ = c.SetReadDeadline(time.Time{})
		t.handlePublicConn(rule.ID, c, br, preface)
		return
	}

	head, meta, err := readHTTPHead(br, maxHTTPHead)
	if err != nil {
		writeHTTPError(c, 400, "bad request")
		_ = c.Close()
		return
	}
	rule, ok := t.findHTTPRule(meta.host, meta.path)
	if !ok {
		writeHTTPError(c, 404, "no matching tunnel for host "+meta.host+meta.path)
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	head = rewriteForwardedHead(head, remoteHost(c), meta.host)
	t.handlePublicConn(rule.ID, c, br, head)
}

type httpRequestMeta struct {
	host string
	path string
}

// findHTTPRule 按 Host + 路径前缀匹配规则，最长路径优先。
func (t *tunnelManager) findHTTPRule(host, reqPath string) (store.Rule, bool) {
	if host == "" {
		return store.Rule{}, false
	}
	var best store.Rule
	bestLen := -1
	for _, r := range t.srv.store.ListRules("") {
		if r.Proto != store.ProtoHTTP || !r.Enabled ||
			!strings.EqualFold(r.Domain, host) || !t.srv.sessions.online(r.DeviceID) {
			continue
		}
		if !matchPath(r.Path, reqPath) {
			continue
		}
		if len(r.Path) > bestLen {
			best = r
			bestLen = len(r.Path)
		}
	}
	return best, bestLen >= 0
}

// findTLSRule 按 SNI 匹配 HTTPS 透传规则；无法看到路径，优先使用无路径规则。
func (t *tunnelManager) findTLSRule(host string) (store.Rule, bool) {
	if host == "" {
		return store.Rule{}, false
	}
	var fallback store.Rule
	bestLen := -1
	for _, r := range t.srv.store.ListRules("") {
		if r.Proto != store.ProtoHTTP || !r.Enabled ||
			!strings.EqualFold(r.Domain, host) || !t.srv.sessions.online(r.DeviceID) {
			continue
		}
		if r.Path == "" {
			return r, true
		}
		if len(r.Path) > bestLen {
			fallback = r
			bestLen = len(r.Path)
		}
	}
	return fallback, bestLen >= 0
}

func matchPath(rulePath, reqPath string) bool {
	if rulePath == "" || rulePath == "/" {
		return true
	}
	if reqPath == "" {
		reqPath = "/"
	}
	if reqPath == rulePath {
		return true
	}
	return strings.HasPrefix(reqPath, rulePath) && len(reqPath) > len(rulePath) && reqPath[len(rulePath)] == '/'
}

// readHTTPHead 读取 HTTP 请求头原始字节（用于原样转发），并解析 Host 与路径。
func readHTTPHead(br *bufio.Reader, max int) ([]byte, httpRequestMeta, error) {
	var head []byte
	for len(head) < max {
		b, err := br.ReadByte()
		if err != nil {
			return nil, httpRequestMeta{}, err
		}
		head = append(head, b)
		if len(head) >= 4 && head[len(head)-4] == '\r' && head[len(head)-3] == '\n' &&
			head[len(head)-2] == '\r' && head[len(head)-1] == '\n' {
			return head, parseHTTPRequest(head), nil
		}
	}
	return nil, httpRequestMeta{}, fmt.Errorf("请求头过大")
}

func parseHTTPRequest(head []byte) httpRequestMeta {
	lines := strings.Split(string(head), "\r\n")
	meta := httpRequestMeta{path: "/"}
	if len(lines) > 0 {
		if parts := strings.SplitN(lines[0], " ", 3); len(parts) >= 2 && parts[1] != "" {
			meta.path = parts[1]
			if i := strings.IndexAny(meta.path, "?#"); i >= 0 {
				meta.path = meta.path[:i]
			}
			if meta.path == "" {
				meta.path = "/"
			}
		}
	}
	meta.host = parseHTTPHost(head)
	return meta
}

// readTLSClientHello 读取并解析 TLS ClientHello，返回原始字节与 SNI。
func readTLSClientHello(br *bufio.Reader, max int) ([]byte, string, error) {
	var preface []byte
	var handshake []byte
	for {
		var hdr [5]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return nil, "", err
		}
		if hdr[0] != 0x16 {
			return nil, "", fmt.Errorf("not a TLS handshake record")
		}
		n := int(binary.BigEndian.Uint16(hdr[3:5]))
		if n <= 0 || len(preface)+5+n > max {
			return nil, "", fmt.Errorf("TLS ClientHello too large")
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			return nil, "", err
		}
		preface = append(preface, hdr[:]...)
		preface = append(preface, payload...)
		handshake = append(handshake, payload...)
		if len(handshake) >= 4 {
			want := 4 + int(handshake[1])<<16 + int(handshake[2])<<8 + int(handshake[3])
			if len(handshake) >= want {
				break
			}
		}
	}
	if len(handshake) < 4 || handshake[0] != 1 {
		return nil, "", fmt.Errorf("not a ClientHello")
	}
	want := 4 + int(handshake[1])<<16 + int(handshake[2])<<8 + int(handshake[3])
	if len(handshake) < want {
		return nil, "", fmt.Errorf("incomplete ClientHello")
	}
	sni := parseSNI(handshake[4:want])
	if sni == "" {
		return nil, "", fmt.Errorf("ClientHello has no SNI")
	}
	return preface, sni, nil
}

func parseSNI(b []byte) string {
	if len(b) < 35 {
		return ""
	}
	p := 2 + 32 // legacy_version + random
	if p >= len(b) {
		return ""
	}
	sidLen := int(b[p])
	p++
	if p+sidLen > len(b) {
		return ""
	}
	p += sidLen
	if p+2 > len(b) {
		return ""
	}
	csLen := int(binary.BigEndian.Uint16(b[p:]))
	p += 2
	if p+csLen > len(b) {
		return ""
	}
	p += csLen
	if p >= len(b) {
		return ""
	}
	compLen := int(b[p])
	p++
	if p+compLen > len(b) {
		return ""
	}
	p += compLen
	if p+2 > len(b) {
		return ""
	}
	extLen := int(binary.BigEndian.Uint16(b[p:]))
	p += 2
	end := p + extLen
	if end > len(b) {
		end = len(b)
	}
	for p+4 <= end {
		typ := binary.BigEndian.Uint16(b[p:])
		l := int(binary.BigEndian.Uint16(b[p+2:]))
		p += 4
		if p+l > end {
			return ""
		}
		if typ == 0 {
			data := b[p : p+l]
			if len(data) < 2 {
				return ""
			}
			listLen := int(binary.BigEndian.Uint16(data))
			q := 2
			for q+3 <= len(data) && q < 2+listLen {
				nameType := data[q]
				nameLen := int(binary.BigEndian.Uint16(data[q+1:]))
				q += 3
				if q+nameLen > len(data) {
					return ""
				}
				if nameType == 0 {
					return strings.ToLower(string(data[q : q+nameLen]))
				}
				q += nameLen
			}
			return ""
		}
		p += l
	}
	return ""
}

// rewriteForwardedHead 重写请求头：去掉客户端伪造的转发头，写入可信来源信息。
func rewriteForwardedHead(head []byte, clientIP, host string) []byte {
	lines := strings.Split(string(head), "\r\n")
	if len(lines) == 0 {
		return head
	}
	out := make([]string, 0, len(lines)+4)
	out = append(out, lines[0])
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		if strings.HasPrefix(low, "x-forwarded-") ||
			strings.HasPrefix(low, "x-real-ip:") ||
			strings.HasPrefix(low, "forwarded:") {
			continue
		}
		out = append(out, line)
	}
	if host != "" {
		out = append(out, "X-Forwarded-Host: "+host)
	}
	if clientIP != "" {
		out = append(out, "X-Forwarded-For: "+clientIP, "X-Real-IP: "+clientIP)
	}
	out = append(out, "X-Forwarded-Proto: http")
	return []byte(strings.Join(out, "\r\n") + "\r\n\r\n")
}

func parseHTTPHost(head []byte) string {
	lines := strings.Split(string(head), "\r\n")
	for _, line := range lines[1:] {
		if len(line) < 5 {
			continue
		}
		if strings.EqualFold(line[:5], "host:") {
			h := strings.TrimSpace(line[5:])
			if strings.HasPrefix(h, "[") {
				if i := strings.IndexByte(h, ']'); i >= 0 {
					h = h[1:i]
				}
			} else if i := strings.IndexByte(h, ':'); i >= 0 {
				h = h[:i]
			}
			return strings.ToLower(h)
		}
	}
	return ""
}

func writeHTTPError(c net.Conn, status int, msg string) {
	body := msg + "\n"
	_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, httpStatusText(status), len(body), body)
}

func httpStatusText(status int) string {
	switch status {
	case 400:
		return "Bad Request"
	case 404:
		return "Not Found"
	case 502:
		return "Bad Gateway"
	default:
		return "Error"
	}
}

func (t *tunnelManager) closeAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	for id, tun := range t.tcp {
		_ = tun.ln.Close()
		delete(t.tcp, id)
	}
	if t.httpLn != nil {
		_ = t.httpLn.Close()
		t.httpLn = nil
	}
	t.httpErr = ""
}
