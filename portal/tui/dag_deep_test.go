package tui

import (
	"strings"
	"testing"
)

func TestDeepChainRendersBlocksNotTheTreeFallback(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	prev := ""
	for i := 0; i < 15; i++ {
		id := "d" + itoa(i)
		x := th(id, 4)
		x.Prompt = id + " task"
		if prev != "" {
			x.DependsOn = []string{prev}
		}
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
		prev = id
	}
	drain(m)
	for i := 0; i < 15; i++ {
		id := "d" + itoa(i)
		if i < 14 {
			m.setBadge(id, func(b *badge) { b.status = "complete" })
		} else {
			m.setBadge(id, func(b *badge) { b.status = "pending" })
		}
	}
	m.refreshList()
	resize(m, 200, 50)
	m.openNavipageForTest("navi")
	v := m.View()
	if strings.Contains(v, "└─ ") {
		t.Errorf("a 15-level chain fell back to the tree connector:\n%s", v)
	}
	if !strings.Contains(v, "┌") {
		t.Errorf("a 15-level chain drew no block diagram:\n%s", v)
	}
}
