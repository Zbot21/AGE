package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStudio(t *testing.T) {
	db := filepath.Join(t.TempDir(), "match.sqlite")
	age(t, 0, "", runArgs(append(bots, "--seed", "7", "--db", db)...)...)
	r, w := io.Pipe()
	done := make(chan int, 1)
	var errOut strings.Builder
	go func() {
		done <- run([]string{"studio", db, "--addr", "127.0.0.1:0", "--cache-budget", "64M", "--viewports-dir", "../../viewports", "--follow"}, strings.NewReader(""), w, &errOut)
		w.Close()
	}()
	line, err := bufio.NewReader(r).ReadString('\n')
	url, ok := strings.CutPrefix(strings.TrimSpace(line), "AGE Studio: ")
	if err != nil || !ok {
		t.Fatalf("%q, %v, %s", line, err, errOut.String())
	}
	for path, want := range map[string]string{"/": "AGE Studio", "/api/studio/meta": `"name":"monbattle"`, "/api/studio/frame": `"entities":[`} {
		res, err := http.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(b), want) {
			t.Errorf("%s: %d %.300s", path, res.StatusCode, b)
		}
	}
	live, err := http.Get(url + "/api/studio/live/stream") // it does not keep Studio from ending
	if err != nil {
		t.Fatal(err)
	}
	defer live.Body.Close()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil { // Studio listens for it
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 || errOut.String() != "" {
			t.Errorf("exit %d: %s", code, errOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Studio does not end")
	}
}

func TestStudioUsage(t *testing.T) {
	db := filepath.Join(t.TempDir(), "match.sqlite")
	age(t, 0, "", runArgs(append(bots, "--seed", "7", "--db", db)...)...)
	for _, bad := range [][]string{
		{}, {db, db}, {db, "--cache-budget", "lots"}, {db, "--cache-budget", "-1"}, {db, "--compare", ""},
		{db, "--dm-http", "http://127.0.0.1:1"}, {db, "--dm-token", "x"},
	} {
		wantText(t, age(t, 2, "", append([]string{"studio"}, bad...)...), "age")
	}
	other := filepath.Join(t.TempDir(), "other.sqlite")
	age(t, 0, "", runArgs(append(bots, "--db", other, "--seed", "99")...)...)
	for _, bad := range [][]string{
		{filepath.Join(t.TempDir(), "none.sqlite")}, {db, "--compare", other}, {db, "--viewports-dir", filepath.Join(t.TempDir(), "none")},
	} {
		wantText(t, age(t, 1, "", append(append([]string{"studio"}, bad...), "--addr", "127.0.0.1:0")...), "age")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	age(t, 1, "", "studio", db, "--addr", l.Addr().String())
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"512M": 512 << 20, "2G": 2 << 30, "64k": 64 << 10, "1MiB": 1 << 20, "100MB": 100 << 20, "4096": 4096,
		"": 0, "M": 0, "0": 0, "-5M": 0, "1.5G": 0, "512BBB": 0, "512I": 0, "512IB": 0, "B": 0, "512MIBB": 0, "512B": 512, "9999999999G": 0, "5X": 0} {
		if got, err := parseSize(in); got != want || (err == nil) != (want > 0) {
			t.Errorf("%q: %d, %v", in, got, err)
		}
	}
}
