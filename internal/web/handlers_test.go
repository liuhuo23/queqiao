package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/liuhuo23/queqiao/internal/store"
)

func TestDeviceMatches(t *testing.T) {
	d := DeviceView{Device: store.Device{
		ID: "dev_abc", Name: "macbook-pro", Hostname: "macbook.local",
		KeyCode: "QIAO-AAAA-BBBB-CCCC", LastIP: "203.0.113.7", OS: "darwin",
		Arch: "arm64", Note: "家里的 NAS", Status: store.StatusActive,
	}}
	for _, q := range []string{"macbook", "DEV_ABC", "qiao-aaaa", "203.0.113", "darwin", "nas", "active"} {
		if !deviceMatches(d, q) {
			t.Fatalf("deviceMatches(%q) 应为 true", q)
		}
	}
	if deviceMatches(d, "no-such") {
		t.Fatal("无关关键词不应匹配")
	}
}

func TestRuleMatches(t *testing.T) {
	r := RuleView{
		Rule:       store.Rule{ID: "rule_abc", Name: "web", Proto: "http", LocalAddr: "127.0.0.1:8080", Domain: "app.example.com", Path: "/api"},
		DeviceName: "macbook-pro",
		PublicAddr: "app.example.com",
	}
	for _, q := range []string{"web", "127.0.0.1", "APP.EXAMPLE", "/api", "macbook", "http"} {
		if !ruleMatches(r, q) {
			t.Fatalf("ruleMatches(%q) 应为 true", q)
		}
	}
	httpRule := RuleView{
		Rule:       store.Rule{ID: "rule_http", Name: "web", Proto: "http", LocalAddr: "host:8181", Domain: "app.example.com", Path: "/api"},
		DeviceName: "macbook-pro",
		PublicAddr: "app.example.com",
	}
	if ruleMatches(httpRule, "0") {
		t.Fatal("HTTP 规则的 remote_port=0 不应参与搜索")
	}
	if ruleMatches(r, "no-such") {
		t.Fatal("无关关键词不应匹配")
	}
}

func TestReadBatchRequest(t *testing.T) {
	req := httptest.NewRequest("POST", "/api/v1/rules/batch", strings.NewReader(
		`{"action":" Enable ","ids":[" a ","b","a","","b"]}`))
	in, err := readBatchRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if in.Action != "enable" {
		t.Fatalf("action 应规范化，got %q", in.Action)
	}
	if len(in.IDs) != 2 || in.IDs[0] != "a" || in.IDs[1] != "b" {
		t.Fatalf("ids 应去空去重，got %#v", in.IDs)
	}

	for _, body := range []string{
		`{"action":"","ids":["a"]}`,
		`{"action":"enable","ids":[]}`,
		`{"action":"enable","ids":["  "]}`,
	} {
		req := httptest.NewRequest("POST", "/api/v1/rules/batch", strings.NewReader(body))
		if _, err := readBatchRequest(req); err == nil {
			t.Fatalf("非法请求应报错: %s", body)
		}
	}
}
