package agentstate

import (
	"path/filepath"
	"testing"
)

// systemd 服务默认不注入 $HOME，此时必须回退到 passwd 里登记的主目录，
// 否则 Agent 启动即失败（"$HOME is not defined"）。
func TestUserHomeFallsBackWhenEnvMissing(t *testing.T) {
	t.Setenv("HOME", "")
	got, err := UserHome()
	if err != nil {
		t.Fatalf("UserHome() 应回退到 /etc/passwd 主目录，却返回错误: %v", err)
	}
	if got == "" {
		t.Fatal("UserHome() 返回空路径")
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("UserHome() 应返回绝对路径，得到 %q", got)
	}
}

func TestUserHomePrefersEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	got, err := UserHome()
	if err != nil {
		t.Fatalf("UserHome() 返回错误: %v", err)
	}
	if got != dir {
		t.Fatalf("应优先使用 $HOME=%q，得到 %q", dir, got)
	}
}

func TestDefaultDirUnderHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	got, err := DefaultDir()
	if err != nil {
		t.Fatalf("DefaultDir() 返回错误: %v", err)
	}
	if want := filepath.Join(dir, ".queqiao"); got != want {
		t.Fatalf("DefaultDir()=%q，期望 %q", got, want)
	}
}
