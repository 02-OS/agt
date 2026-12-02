package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNonLoopbackListenExits(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:1", "192.168.1.20:1", ":8787"} {
		t.Run(addr, func(t *testing.T) {
			t.Setenv("AGT_LISTEN", addr)
			old := os.Stderr
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stderr = w
			t.Cleanup(func() { os.Stderr = old })
			code := run()
			_ = w.Close()
			os.Stderr = old
			out, _ := io.ReadAll(r)
			_ = r.Close()
			if code == 0 {
				t.Fatal("startup succeeded")
			}
			if !strings.Contains(string(out), "AGT_LISTEN") {
				t.Fatalf("exit %d log %s", code, out)
			}
		})
	}
}

func TestWriteDaemonMarksRecordsBoundAddr(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	dir := t.TempDir()
	bound := ln.Addr().String()
	remove := writeDaemonMarks(dir, bound)

	raw, err := os.ReadFile(filepath.Join(dir, "agtd.addr"))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(raw))
	want := "http://" + bound
	if got != want || strings.HasSuffix(got, ":0") {
		t.Fatalf("agtd.addr = %q, want %q", got, want)
	}

	remove()
	for _, name := range []string{"agtd.pid", "agtd.addr"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remained after cleanup: %v", name, err)
		}
	}
}
