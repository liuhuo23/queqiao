package server

import (
	"strings"
	"testing"
)

func TestMatchPath(t *testing.T) {
	cases := []struct {
		rule, req string
		want      bool
	}{
		{"", "/anything", true},
		{"/", "/anything", true},
		{"/api", "/api", true},
		{"/api", "/api/users", true},
		{"/api", "/apiv2", false},
		{"/api", "/other", false},
		{"/api/v1", "/api/v1/users", true},
	}
	for _, c := range cases {
		if got := matchPath(c.rule, c.req); got != c.want {
			t.Errorf("matchPath(%q, %q) = %v, want %v", c.rule, c.req, got, c.want)
		}
	}
}

func TestRewriteForwardedHead(t *testing.T) {
	head := []byte("GET / HTTP/1.1\r\nHost: app.example.com\r\nX-Forwarded-For: 6.6.6.6\r\nX-Real-IP: 6.6.6.6\r\n\r\n")
	out := string(rewriteForwardedHead(head, "1.2.3.4", "app.example.com"))
	if !strings.Contains(out, "X-Forwarded-For: 1.2.3.4\r\n") {
		t.Fatalf("应写入可信 X-Forwarded-For: %q", out)
	}
	if strings.Contains(out, "6.6.6.6") {
		t.Fatalf("客户端伪造的转发头应被移除: %q", out)
	}
	if !strings.Contains(out, "X-Forwarded-Proto: http\r\n") {
		t.Fatalf("应写入 X-Forwarded-Proto: %q", out)
	}
}
