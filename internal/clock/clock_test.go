package clock

import (
	"context"
	"testing"
	"time"
)

func TestManual(t *testing.T) {
	start := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	m := NewManual(start)
	a := m.After(5 * time.Second)
	b := m.After(2 * time.Second)
	tk := m.NewTicker(3 * time.Second)
	if next, _ := m.Next(); !next.Equal(start.Add(2 * time.Second)) {
		t.Fatalf("Next = %v", next)
	}
	m.Advance(4 * time.Second)
	select {
	case at := <-b:
		if !at.Equal(start.Add(2 * time.Second)) {
			t.Errorf("b fired at %v", at)
		}
	default:
		t.Fatal("b did not fire")
	}
	select {
	case <-a:
		t.Fatal("a fired early")
	default:
	}
	if at := <-tk.C(); !at.Equal(start.Add(3 * time.Second)) {
		t.Errorf("tick at %v", at)
	}
	m.Advance(3 * time.Second)
	<-a
	<-tk.C()
	tk.Stop()
	if _, ok := m.Next(); ok {
		t.Error("timers left after stop")
	}
	if got := m.Now(); !got.Equal(start.Add(7 * time.Second)) {
		t.Errorf("Now = %v", got)
	}
	if m.Step(start.Add(time.Hour)) {
		t.Error("Step moved without pending waits")
	}
}

func TestSleepUsesProcessClock(t *testing.T) {
	m := NewManual(time.Unix(0, 0))
	Use(m)
	defer Use(System{})
	done := make(chan bool)
	go func() { done <- Sleep(context.Background(), time.Minute) }()
	for {
		if _, ok := m.Next(); ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	m.Advance(time.Minute)
	if !<-done {
		t.Fatal("Sleep returned false")
	}
}
