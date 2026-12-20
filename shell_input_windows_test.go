//go:build windows

package main

import (
	"os"
	"sync"
	"testing"
)

func TestDrainShellInputPipeReadsBufferedBytesAfterClose(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := w.Write([]byte("abc")); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := drainShellInputPipe(r)
	if err != nil {
		t.Fatalf("drainShellInputPipe: %v", err)
	}
	if string(got) != "abc" {
		t.Fatalf("drained %q, want abc", got)
	}
}

func TestDrainShellInputPipeEmptyAfterClose(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := drainShellInputPipe(r)
	if err != nil {
		t.Fatalf("drainShellInputPipe: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("drained %q, want empty", got)
	}
}

func TestShellInputPumpRestoreOrder(t *testing.T) {
	p := &shellInputPump{buf: []byte("later")}
	p.cond = sync.NewCond(&p.mu)
	p.restore([]byte("unread"), []byte("unwritten"))

	got := make([]byte, len("unreadunwrittenlater"))
	n, err := p.Read(got)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(got[:n]) != "unreadunwrittenlater" {
		t.Fatalf("restored order = %q, want %q", got[:n], "unreadunwrittenlater")
	}
}
