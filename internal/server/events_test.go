package server

import (
	"testing"
	"time"

	"github.com/liuhuo23/queqiao/internal/web"
)

func TestEventRingPage(t *testing.T) {
	r := newEventRing(10)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 5 {
		r.add(web.LogEntry{
			At:  base.Add(time.Duration(i) * time.Second),
			Msg: string(rune('a' + i)),
		})
	}

	page1, more := r.page(time.Time{}, 2)
	if !more || len(page1) != 2 || page1[0].Msg != "e" || page1[1].Msg != "d" {
		t.Fatalf("第一页不符: more=%v entries=%+v", more, page1)
	}
	page2, more := r.page(page1[1].At, 2)
	if !more || len(page2) != 2 || page2[0].Msg != "c" || page2[1].Msg != "b" {
		t.Fatalf("第二页不符: more=%v entries=%+v", more, page2)
	}
	page3, more := r.page(page2[1].At, 2)
	if more || len(page3) != 1 || page3[0].Msg != "a" {
		t.Fatalf("最后一页不符: more=%v entries=%+v", more, page3)
	}
}
