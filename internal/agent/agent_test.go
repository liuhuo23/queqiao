package agent

import (
	"net"
	"testing"
)

func TestProbeLocalReachableAndClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if ok, msg := probeLocal(addr); !ok {
		t.Fatalf("监听中的地址应可达，got ok=%v err=%q", ok, msg)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if ok, msg := probeLocal(addr); ok {
		t.Fatalf("已关闭的端口不应可达，got ok=%v err=%q", ok, msg)
	}
}
