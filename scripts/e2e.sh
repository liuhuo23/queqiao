#!/usr/bin/env bash
# 端到端冒烟测试：起服务端 -> Agent 待审批 -> 网页 API 批准 -> 建映射 -> 公网端口访问本地 HTTP。
# 只用 127.0.0.1，不依赖外网与 root。
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK="${E2E_WORK:-$ROOT/.e2e}"
rm -rf "$WORK"
mkdir -p "$WORK/www" "$WORK/agent" "$WORK/data"

export GOPATH="$ROOT/.gomodcache/gopath"
export GOMODCACHE="$ROOT/.gomodcache/gopath/pkg/mod"
export GOCACHE="$ROOT/.gomodcache/build"
export GOFLAGS=-mod=mod

CONTROL="${E2E_CONTROL:-127.0.0.1:17600}"
WEB="${E2E_WEB:-127.0.0.1:17610}"
LOCAL_HTTP="${E2E_LOCAL_HTTP:-127.0.0.1:18080}"
ECHO_HTTP="${E2E_ECHO_HTTP:-127.0.0.1:18081}"
HTTP_ADDR="${E2E_HTTP_ADDR:-127.0.0.1:18082}"
TLS_HTTP="${E2E_TLS_HTTP:-127.0.0.1:18443}"
REMOTE_PORT="${E2E_REMOTE_PORT:-39125}"

PIDS=""
cleanup() {
  for pid in $PIDS; do
    kill "$pid" 2>/dev/null || true
  done
  # 某些 shell/包装器返回的 $! 不是真实进程号；按工作目录/端口兜底清理本次测试进程。
  if command -v pkill >/dev/null 2>&1; then
    pkill -f "$WORK/queqiaod" 2>/dev/null || true
    pkill -f "$WORK/queqiao" 2>/dev/null || true
    pkill -f "http.server ${LOCAL_PORT:-__none__}" 2>/dev/null || true
    pkill -f "$WORK/echo.py" 2>/dev/null || true
    pkill -f "$WORK/tls_echo.py" 2>/dev/null || true
  fi
  wait 2>/dev/null || true
}
trap cleanup EXIT

require_free_port() {
  python3 - "$1" <<'PY'
import socket, sys
port = int(sys.argv[1])
s = socket.socket()
try:
    s.bind(("127.0.0.1", port))
except OSError:
    sys.exit(1)
finally:
    s.close()
PY
}

for port in "${CONTROL##*:}" "${WEB##*:}" "${LOCAL_HTTP##*:}" "${ECHO_HTTP##*:}" \
            "${HTTP_ADDR##*:}" "${TLS_HTTP##*:}" "$REMOTE_PORT"; do
  if ! require_free_port "$port"; then
    echo "FAIL: 端口 $port 已被占用；请先停掉旧的 e2e 进程。"
    exit 1
  fi
done

fail() { echo "FAIL: $*"; echo "--- queqiaod.log ---"; tail -50 "$WORK/queqiaod.log" 2>/dev/null; echo "--- agent.log ---"; tail -50 "$WORK/agent.log" 2>/dev/null; exit 1; }

BUILD_EXTRA=""
if [ "${QUEQIAO_RACE:-}" = "1" ]; then
  BUILD_EXTRA="-race"
  echo "==> 构建（race detector 已开启）"
fi

echo "==> 构建"
(cd "$ROOT" && go build $BUILD_EXTRA -o "$WORK/queqiaod" ./cmd/queqiaod && go build $BUILD_EXTRA -o "$WORK/queqiao" ./cmd/queqiao) || fail "构建失败"

cat > "$WORK/queqiaod.json" <<JSON
{
  "control_addr": "$CONTROL",
  "web_addr": "$WEB",
  "data_dir": "$WORK/data",
  "public_host": "127.0.0.1",
  "public_bind_addr": "127.0.0.1",
  "http_addr": "$HTTP_ADDR",
  "port_range": [39120, 39130],
  "log_level": "debug",
  "log_format": "text"
}
JSON

echo "==> 启动服务端"
"$WORK/queqiaod" -config "$WORK/queqiaod.json" > "$WORK/queqiaod.log" 2>&1 &
PIDS="$PIDS $!"

for _ in $(seq 1 100); do
  curl -sf "http://$WEB/api/v1/health" > /dev/null 2>&1 && break
  sleep 0.1
done
curl -sf "http://$WEB/api/v1/health" > /dev/null || fail "服务端未启动"

echo "==> 启动 Agent（首次连接应处于待审批）"
"$WORK/queqiao" -s "$CONTROL" -state-dir "$WORK/agent" -log-level debug > "$WORK/agent.log" 2>&1 &
PIDS="$PIDS $!"

PW=$(sed -n 's/^密码:   //p' "$WORK/data/initial-admin.txt")
[ -n "$PW" ] || fail "未找到初始管理员密码文件"

echo "==> 登录管理台"
LOGIN=$(curl -sf -X POST "http://$WEB/api/v1/auth/login" \
  -H 'Content-Type: application/json' \
  -d "{\"username\":\"admin\",\"password\":\"$PW\"}" \
  -c "$WORK/cookies.txt") || fail "登录失败"
CSRF=$(echo "$LOGIN" | python3 -c 'import sys,json;print(json.load(sys.stdin)["csrf_token"])') || fail "解析登录响应失败"
[ -n "$CSRF" ] || fail "空 CSRF"

echo "==> 安全负例：未登录 / CSRF / 未知 API"
CODE=$(curl -s -o /dev/null -w '%{http_code}' "http://$WEB/api/v1/devices")
[ "$CODE" = "401" ] || fail "未登录访问设备列表应 401, got $CODE"
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/devices/x/approve" -H 'Content-Type: application/json' -d '{}')
[ "$CODE" = "403" ] || fail "缺少 CSRF 头的写请求应 403, got $CODE"
CODE=$(curl -s -o /dev/null -w '%{http_code}' "http://$WEB/api/v1/no-such-endpoint")
[ "$CODE" = "404" ] || fail "未知 API 应 404, got $CODE"

echo "==> 等待设备出现并批准"
DEV_ID=""
for _ in $(seq 1 100); do
  DEV_ID=$(curl -s -b "$WORK/cookies.txt" "http://$WEB/api/v1/devices" | python3 -c 'import sys,json;ds=json.load(sys.stdin)["devices"];print(ds[0]["id"] if ds else "")')
  [ -n "$DEV_ID" ] && break
  sleep 0.2
done
[ -n "$DEV_ID" ] || fail "设备未注册"

curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/devices/$DEV_ID/approve" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' -d '{"name":"e2e-host"}' \
  > "$WORK/approve.json" || fail "批准设备失败"
python3 -c 'import sys,json;d=json.load(open(sys.argv[1]));assert d["status"]=="active",d' "$WORK/approve.json" || fail "设备未变为 active"

echo "==> 等待 Agent 上线"
ONLINE=""
for _ in $(seq 1 200); do
  ONLINE=$(curl -s -b "$WORK/cookies.txt" "http://$WEB/api/v1/devices" | python3 -c 'import sys,json;d=json.load(sys.stdin)["devices"][0];print("yes" if d["online"] else "no")')
  [ "$ONLINE" = "yes" ] && break
  sleep 0.2
done
[ "$ONLINE" = "yes" ] || fail "Agent 未上线"

echo "==> 创建映射 $LOCAL_HTTP -> :$REMOTE_PORT"
RULE_JSON=$(curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/rules" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"device_id\":\"$DEV_ID\",\"name\":\"e2e\",\"proto\":\"tcp\",\"local_addr\":\"$LOCAL_HTTP\",\"remote_port\":$REMOTE_PORT,\"enabled\":true}") || fail "创建映射失败"
RULE_ID=$(echo "$RULE_JSON" | python3 -c 'import sys,json;print(json.load(sys.stdin)["id"])') || fail "解析映射失败"

echo "hello-queqiao-e2e" > "$WORK/www/hello.txt"
LOCAL_HOST="${LOCAL_HTTP%:*}"
LOCAL_PORT="${LOCAL_HTTP##*:}"
( cd "$WORK/www" && exec python3 -m http.server "$LOCAL_PORT" --bind "$LOCAL_HOST" ) > "$WORK/http.log" 2>&1 &
PIDS="$PIDS $!"

echo "==> 通过公网端口访问本地服务"
BODY=""
for _ in $(seq 1 100); do
  BODY=$(curl -s --max-time 3 "http://127.0.0.1:$REMOTE_PORT/hello.txt" || true)
  [ "$BODY" = "hello-queqiao-e2e" ] && break
  sleep 0.2
done
[ "$BODY" = "hello-queqiao-e2e" ] || fail "隧道请求失败，响应: '$BODY'"

echo "==> M2: HTTP 路径路由 + X-Forwarded-For"
cat > "$WORK/echo.py" <<'PY'
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps({
            "path": self.path,
            "xff": self.headers.get("X-Forwarded-For", ""),
            "xreal": self.headers.get("X-Real-IP", ""),
            "proto": self.headers.get("X-Forwarded-Proto", ""),
            "host": self.headers.get("X-Forwarded-Host", ""),
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
PY
python3 "$WORK/echo.py" "${ECHO_HTTP##*:}" > "$WORK/echo.log" 2>&1 &
PIDS="$PIDS $!"

HTTP_RULE_JSON=$(curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/rules" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"device_id\":\"$DEV_ID\",\"name\":\"http-e2e\",\"proto\":\"http\",\"local_addr\":\"$ECHO_HTTP\",\"domain\":\"app.e2e.test\",\"path\":\"/api\",\"enabled\":true}") || fail "创建 HTTP 映射失败"
HTTP_RULE_ID=$(echo "$HTTP_RULE_JSON" | python3 -c 'import sys,json;print(json.load(sys.stdin)["id"])') || fail "解析 HTTP 映射失败"

RESP=""
for _ in $(seq 1 50); do
  RESP=$(curl -s --max-time 2 -H 'Host: app.e2e.test' "http://$HTTP_ADDR/api/users?x=1" || true)
  [ -n "$RESP" ] && break
  sleep 0.2
done
echo "$RESP" | grep -q '"path": "/api/users?x=1"' || fail "路径未原样转发: $RESP"
echo "$RESP" | grep -q '"xff": "127.0.0.1"' || fail "缺少 X-Forwarded-For: $RESP"
echo "$RESP" | grep -q '"xreal": "127.0.0.1"' || fail "缺少 X-Real-IP: $RESP"
echo "$RESP" | grep -q '"proto": "http"' || fail "缺少 X-Forwarded-Proto: $RESP"
echo "$RESP" | grep -q '"host": "app.e2e.test"' || fail "缺少 X-Forwarded-Host: $RESP"

CODE=$(curl -s -o /dev/null -w '%{http_code}' -H 'Host: app.e2e.test' "http://$HTTP_ADDR/other")
[ "$CODE" = "404" ] || fail "路径不匹配应 404, got $CODE"

echo "==> M2: SSE 推送状态变更"
curl -sN --max-time 8 -b "$WORK/cookies.txt" "http://$WEB/api/v1/events" > "$WORK/sse.log" 2>&1 &
PIDS="$PIDS $!"
sleep 0.5
curl -sf -b "$WORK/cookies.txt" -X PATCH "http://$WEB/api/v1/rules/$HTTP_RULE_ID" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' -d '{"enabled":false}' > /dev/null || fail "SSE 触发变更失败"
sleep 0.5
grep -q "event: ready" "$WORK/sse.log" || fail "SSE 缺少 ready"
grep -q "event: update" "$WORK/sse.log" || fail "SSE 未推送 update"
curl -sf -b "$WORK/cookies.txt" -X PATCH "http://$WEB/api/v1/rules/$HTTP_RULE_ID" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' -d '{"enabled":true}' > /dev/null || fail "恢复 HTTP 映射失败"

echo "==> M2: Agent 健康检查上报"
HEALTHY=""
for _ in $(seq 1 60); do
  RULES_JSON=$(curl -s -b "$WORK/cookies.txt" "http://$WEB/api/v1/rules?device_id=$DEV_ID")
  if echo "$RULES_JSON" | python3 -c 'import sys,json;rs=json.load(sys.stdin)["rules"];r=[x for x in rs if x["id"]==sys.argv[1]][0];sys.exit(0 if r.get("healthy") is True else 1)' "$HTTP_RULE_ID"; then
    HEALTHY="yes"
    break
  fi
  sleep 0.25
done
[ "$HEALTHY" = "yes" ] || fail "Agent 未上报映射健康状态"

echo "==> M2: HTTPS SNI 透传"
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$WORK/tls.key" -out "$WORK/tls.crt" -days 1 \
  -subj "/CN=tls.e2e.test" -addext "subjectAltName=DNS:tls.e2e.test" > /dev/null 2>&1 || fail "生成 TLS 证书失败"
cat > "$WORK/tls_echo.py" <<'PY'
import ssl, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body = b"tls-ok"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass

ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(sys.argv[1], sys.argv[2])
srv = HTTPServer(("127.0.0.1", int(sys.argv[3])), H)
srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
srv.serve_forever()
PY
python3 "$WORK/tls_echo.py" "$WORK/tls.crt" "$WORK/tls.key" "${TLS_HTTP##*:}" > "$WORK/tls.log" 2>&1 &
PIDS="$PIDS $!"

curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/rules" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"device_id\":\"$DEV_ID\",\"name\":\"https-e2e\",\"proto\":\"http\",\"local_addr\":\"$TLS_HTTP\",\"domain\":\"tls.e2e.test\",\"path\":\"\",\"enabled\":true}" > /dev/null || fail "创建 HTTPS 映射失败"

TLS_BODY=""
for _ in $(seq 1 50); do
  TLS_BODY=$(curl -sk --max-time 3 --resolve "tls.e2e.test:${HTTP_ADDR##*:}:127.0.0.1" "https://tls.e2e.test:${HTTP_ADDR##*:}/" || true)
  [ "$TLS_BODY" = "tls-ok" ] && break
  sleep 0.2
done
[ "$TLS_BODY" = "tls-ok" ] || fail "HTTPS SNI 透传失败，响应: '$TLS_BODY'"

echo "==> 校验配置下发：禁用映射后公网端口应关闭"
curl -sf -b "$WORK/cookies.txt" -X PATCH "http://$WEB/api/v1/rules/$RULE_ID" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' -d '{"enabled":false}' > /dev/null || fail "禁用映射失败"
sleep 0.5
if curl -s --max-time 2 "http://127.0.0.1:$REMOTE_PORT/hello.txt" > /dev/null 2>&1; then
  fail "禁用后端口仍然可访问"
fi

echo "==> M3: 搜索与批量映射操作"
curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/rules" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"device_id\":\"$DEV_ID\",\"name\":\"batch-a\",\"proto\":\"tcp\",\"local_addr\":\"$LOCAL_HTTP\",\"remote_port\":39126,\"enabled\":true}" > "$WORK/batch-a.json" || fail "创建 batch-a 失败"
curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/rules" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"device_id\":\"$DEV_ID\",\"name\":\"batch-b\",\"proto\":\"tcp\",\"local_addr\":\"$LOCAL_HTTP\",\"remote_port\":39127,\"enabled\":true}" > "$WORK/batch-b.json" || fail "创建 batch-b 失败"
BATCH_A=$(python3 -c 'import sys,json;print(json.load(open(sys.argv[1]))["id"])' "$WORK/batch-a.json")
BATCH_B=$(python3 -c 'import sys,json;print(json.load(open(sys.argv[1]))["id"])' "$WORK/batch-b.json")

curl -sf -b "$WORK/cookies.txt" "http://$WEB/api/v1/rules?q=batch-a" > "$WORK/search-rules.json" || fail "搜索映射失败"
python3 -c 'import sys,json;rs=json.load(open(sys.argv[1]))["rules"];assert len(rs)==1 and rs[0]["name"]=="batch-a",rs' "$WORK/search-rules.json" || fail "映射搜索结果不正确"
curl -sf -b "$WORK/cookies.txt" "http://$WEB/api/v1/devices?q=e2e-host" > "$WORK/search-devices.json" || fail "搜索设备失败"
python3 -c 'import sys,json;ds=json.load(open(sys.argv[1]))["devices"];assert len(ds)==1 and ds[0]["name"]=="e2e-host",ds' "$WORK/search-devices.json" || fail "设备搜索结果不正确"
curl -sf -b "$WORK/cookies.txt" "http://$WEB/api/v1/devices?q=no-such-device" > "$WORK/search-none.json" || fail "空搜索失败"
python3 -c 'import sys,json;assert json.load(open(sys.argv[1]))["devices"]==[]' "$WORK/search-none.json" || fail "空搜索结果应为空"

for action in disable enable; do
  curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/rules/batch" \
    -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
    -d "{\"action\":\"$action\",\"ids\":[\"$BATCH_A\",\"$BATCH_B\"]}" > "$WORK/batch-rules-$action.json" || fail "批量 $action 失败"
  python3 -c 'import sys,json;rs=json.load(open(sys.argv[1]))["results"];assert len(rs)==2 and all(r["ok"] for r in rs),rs' "$WORK/batch-rules-$action.json" || fail "批量 $action 结果不正确"
done
curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/rules/batch" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"action\":\"delete\",\"ids\":[\"$BATCH_A\",\"$BATCH_B\"]}" > "$WORK/batch-rules-delete.json" || fail "批量删除映射失败"
python3 -c 'import sys,json;rs=json.load(open(sys.argv[1]))["results"];assert len(rs)==2 and all(r["ok"] for r in rs),rs' "$WORK/batch-rules-delete.json" || fail "批量删除结果不正确"
curl -sf -b "$WORK/cookies.txt" "http://$WEB/api/v1/rules?q=batch-" > "$WORK/search-deleted.json" || fail "复核批量删除失败"
python3 -c 'import sys,json;assert json.load(open(sys.argv[1]))["rules"]==[]' "$WORK/search-deleted.json" || fail "批量删除后仍有残留映射"

echo "==> 校验批量封禁设备"
curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/devices/batch" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"action\":\"block\",\"ids\":[\"$DEV_ID\"]}" > "$WORK/batch-block.json" || fail "批量封禁失败"
python3 -c 'import sys,json;rs=json.load(open(sys.argv[1]))["results"];assert len(rs)==1 and rs[0]["ok"],rs' "$WORK/batch-block.json" || fail "批量封禁结果不正确"
sleep 0.5
for _ in $(seq 1 50); do
  ONLINE=$(curl -s -b "$WORK/cookies.txt" "http://$WEB/api/v1/devices" | python3 -c 'import sys,json;d=json.load(sys.stdin)["devices"][0];print("yes" if d["online"] else "no")')
  [ "$ONLINE" = "no" ] && break
  sleep 0.2
done
[ "$ONLINE" = "no" ] || fail "封禁后设备仍在线"

echo "==> 校验审计日志"
AUDIT=$(curl -sf -b "$WORK/cookies.txt" "http://$WEB/api/v1/logs?kind=audit&limit=20")
echo "$AUDIT" | grep -q "device.approve" || fail "审计日志缺少 device.approve"

echo "==> M3: 日志分页"
curl -sf -b "$WORK/cookies.txt" --get "http://$WEB/api/v1/logs" \
  --data-urlencode "kind=audit" --data-urlencode "limit=2" > "$WORK/log-page1.json" || fail "日志第一页失败"
python3 -c 'import sys,json;d=json.load(open(sys.argv[1]));assert d["has_more"] and len(d["logs"])==2 and d["next_before"],d' "$WORK/log-page1.json" || fail "日志第一页分页字段不正确"
NEXT_BEFORE=$(python3 -c 'import sys,json;print(json.load(open(sys.argv[1]))["next_before"])' "$WORK/log-page1.json")
curl -sf -b "$WORK/cookies.txt" --get "http://$WEB/api/v1/logs" \
  --data-urlencode "kind=audit" --data-urlencode "limit=2" --data-urlencode "before=$NEXT_BEFORE" > "$WORK/log-page2.json" || fail "日志第二页失败"
python3 - "$WORK/log-page1.json" "$WORK/log-page2.json" <<'PY' || fail "日志分页游标不正确"
import json, sys
from datetime import datetime

def parse(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))

p1 = json.load(open(sys.argv[1]))
p2 = json.load(open(sys.argv[2]))
assert len(p2["logs"]) == 2, p2
assert all(parse(a["at"]) < parse(p1["next_before"]) for a in p2["logs"]), (p1, p2)
assert p1["logs"][-1] != p2["logs"][0], (p1, p2)
PY
curl -sf -b "$WORK/cookies.txt" --get "http://$WEB/api/v1/logs" \
  --data-urlencode "kind=audit" --data-urlencode "limit=1000" > "$WORK/log-all.json" || fail "日志全量失败"
python3 -c 'import sys,json;d=json.load(open(sys.argv[1]));assert not d["has_more"],d' "$WORK/log-all.json" || fail "审计总量应在一页内"

echo "==> M3: 批量设备解封"
curl -sf -b "$WORK/cookies.txt" -X POST "http://$WEB/api/v1/devices/batch" \
  -H "X-Queqiao-CSRF: $CSRF" -H 'Content-Type: application/json' \
  -d "{\"action\":\"unblock\",\"ids\":[\"$DEV_ID\"]}" > "$WORK/batch-devices.json" || fail "批量解封失败"
python3 -c 'import sys,json;rs=json.load(open(sys.argv[1]))["results"];assert len(rs)==1 and rs[0]["ok"],rs' "$WORK/batch-devices.json" || fail "批量解封结果不正确"
curl -sf -b "$WORK/cookies.txt" "http://$WEB/api/v1/devices?q=e2e-host" > "$WORK/device-unblocked.json" || fail "复核解封失败"
python3 -c 'import sys,json;ds=json.load(open(sys.argv[1]))["devices"];assert ds and ds[0]["status"]=="active",ds' "$WORK/device-unblocked.json" || fail "设备未恢复 active"

echo
echo "PASS: 端到端冒烟测试全部通过"
echo "  设备: $DEV_ID"
echo "  映射: $RULE_ID -> 127.0.0.1:$REMOTE_PORT"
