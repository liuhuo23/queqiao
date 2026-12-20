package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDeviceCRUDAndPersistence(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := s.AddDevice(&Device{PublicKey: "pk1", KeyCode: "QIAO-AAAA-BBBB-CCCC", Status: StatusPending, MachineID: "mid1", Hostname: "h1"})
	if err != nil {
		t.Fatal(err)
	}
	if dev.ID == "" || dev.CreatedAt.IsZero() {
		t.Fatal("ID/CreatedAt 应自动填充")
	}
	if _, err := s.AddDevice(&Device{PublicKey: "pk1"}); err != ErrConflict {
		t.Fatal("重复公钥应冲突")
	}
	if got, ok := s.GetDeviceByPublicKey("pk1"); !ok || got.ID != dev.ID {
		t.Fatal("按公钥查询失败")
	}
	updated, err := s.UpdateDevice(dev.ID, func(d *Device) error {
		d.Status = StatusActive
		return nil
	})
	if err != nil || updated.Status != StatusActive {
		t.Fatalf("更新失败: %v", err)
	}
	if rev := s.BumpConfigRevision(); rev != 1 || s.ConfigRevision() != 1 {
		t.Fatal("配置版本未递增")
	}
	_ = s.Close()

	// 重新打开验证持久化。
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, ok := s2.GetDevice(dev.ID)
	if !ok || got.Status != StatusActive || got.MachineID != "mid1" {
		t.Fatal("重新加载后数据不一致")
	}
	if s2.ConfigRevision() != 1 {
		t.Fatal("配置版本未持久化")
	}
}

func TestRulesUniqueness(t *testing.T) {
	s := newStore(t)
	dev, _ := s.AddDevice(&Device{PublicKey: "pk", Status: StatusActive})
	r1, err := s.AddRule(&Rule{DeviceID: dev.ID, Proto: ProtoTCP, LocalAddr: "127.0.0.1:8080", RemotePort: 39001, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if !s.PortInUse(39001, "") {
		t.Fatal("端口应被占用")
	}
	if s.PortInUse(39001, r1.ID) {
		t.Fatal("排除自身后不应被占用")
	}
	if s.PortInUse(39002, "") {
		t.Fatal("未使用端口不应被占用")
	}
	if _, err := s.AddRule(&Rule{DeviceID: dev.ID, Proto: ProtoHTTP, LocalAddr: "127.0.0.1:8080", Domain: "a.example.com", Path: "/api"}); err != nil {
		t.Fatal(err)
	}
	if !s.DomainPathInUse("A.example.com", "/api", "") {
		t.Fatal("域名+路径匹配应大小写不敏感")
	}
	if s.DomainPathInUse("A.example.com", "/other", "") {
		t.Fatal("不同路径不应冲突")
	}
	if _, err := s.AddRule(&Rule{DeviceID: dev.ID, Proto: ProtoHTTP, LocalAddr: "127.0.0.1:8080", Domain: "A.example.com", Path: "/api"}); err != ErrConflict {
		t.Fatal("相同域名+路径应冲突")
	}
	if err := s.DeleteRule(r1.ID); err != nil || s.PortInUse(39001, "") {
		t.Fatal("删除规则失败")
	}
}

func TestBatchRuleUpdateAndDelete(t *testing.T) {
	s := newStore(t)
	dev, _ := s.AddDevice(&Device{PublicKey: "pk", Status: StatusActive})
	mk := func(name string) *Rule {
		t.Helper()
		r, err := s.AddRule(&Rule{DeviceID: dev.ID, Name: name, Proto: ProtoTCP, LocalAddr: "127.0.0.1:8080", RemotePort: 39100 + len(s.ListRules("")), Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r1, r2, r3 := mk("a"), mk("b"), mk("c")

	updated, err := s.BatchUpdateRules([]string{r1.ID, r2.ID, "missing"}, func(r *Rule) bool {
		if r.ID == r2.ID {
			return false
		}
		r.Enabled = false
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(updated) != 1 || updated[0].ID != r1.ID || updated[0].Enabled {
		t.Fatalf("批量更新结果不符: %+v", updated)
	}
	if got, _ := s.GetRule(r2.ID); !got.Enabled {
		t.Fatal("返回 false 的规则不应被修改")
	}

	deleted, err := s.BatchDeleteRules([]string{r1.ID, r3.ID, "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 2 {
		t.Fatalf("应删除 2 条规则，实际 %d", len(deleted))
	}
	if _, ok := s.GetRule(r1.ID); ok {
		t.Fatal("r1 应已删除")
	}
	if _, ok := s.GetRule(r2.ID); !ok {
		t.Fatal("r2 应保留")
	}
}

func TestDeleteDeviceCascadesRules(t *testing.T) {
	s := newStore(t)
	dev, _ := s.AddDevice(&Device{PublicKey: "pk", Status: StatusActive})
	if _, err := s.AddRule(&Rule{DeviceID: dev.ID, Proto: ProtoTCP, LocalAddr: "127.0.0.1:8080", RemotePort: 39003}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteDevice(dev.ID); err != nil {
		t.Fatal(err)
	}
	if len(s.ListRules("")) != 0 {
		t.Fatal("删除设备应级联删除规则")
	}
}

func TestSettingsAndAudit(t *testing.T) {
	s := newStore(t)
	if s.Settings().MaxDevices != DefaultSettings().MaxDevices {
		t.Fatal("默认设置不正确")
	}
	if _, err := s.UpdateSettings(func(x *Settings) error {
		x.PublicHost = "example.com"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if s.Settings().PublicHost != "example.com" {
		t.Fatal("设置未更新")
	}
	if err := s.AppendAudit(AuditEntry{Action: "device.approve", Target: "dev_1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAudit(AuditEntry{Action: "rule.create"}); err != nil {
		t.Fatal(err)
	}
	entries := s.RecentAudit(10)
	if len(entries) != 2 || entries[0].Action != "rule.create" {
		t.Fatalf("审计顺序错误: %+v", entries)
	}
	if entries[0].At.IsZero() {
		t.Fatal("审计时间未填充")
	}
	// 重新打开后审计文件仍可读取。
	dir := s.Dir()
	_ = s.Close()
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if len(s2.RecentAudit(10)) != 2 {
		t.Fatal("审计未持久化")
	}
	if fi, err := os.Stat(filepath.Join(dir, "audit.jsonl")); err != nil || fi.Size() == 0 {
		t.Fatal("审计文件不存在")
	}
}

func TestAuditPage(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 5 {
		if err := s.AppendAudit(AuditEntry{
			At:     base.Add(time.Duration(i) * time.Second),
			Action: string(rune('a' + i)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	page1, more := s.AuditPage(time.Time{}, 2)
	if !more || len(page1) != 2 || page1[0].Action != "e" || page1[1].Action != "d" {
		t.Fatalf("第一页不符: more=%v entries=%+v", more, page1)
	}
	page2, more := s.AuditPage(page1[1].At, 2)
	if !more || len(page2) != 2 || page2[0].Action != "c" || page2[1].Action != "b" {
		t.Fatalf("第二页不符: more=%v entries=%+v", more, page2)
	}
	page3, more := s.AuditPage(page2[1].At, 2)
	if more || len(page3) != 1 || page3[0].Action != "a" {
		t.Fatalf("最后一页不符: more=%v entries=%+v", more, page3)
	}
}
