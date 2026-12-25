// SPDX-License-Identifier: Apache-2.0

package appenv

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestASocketMadeAgainIsReportedAndOtherFilesAreNot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.sock")
	listen := func() net.Listener {
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	first := listen()

	done := make(chan struct{})
	defer close(done)
	remade := watchSockets([]string{path}, done)

	if err := os.WriteFile(filepath.Join(dir, "other"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-remade:
		t.Fatalf("%s reported with the socket untouched", p)
	case <-time.After(100 * time.Millisecond):
	}

	// What a server does when it starts again.
	first.Close()
	os.Remove(path)
	defer listen().Close()
	select {
	case p := <-remade:
		if p != path {
			t.Fatalf("reported %s, want %s", p, path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the socket was made again and nothing was reported")
	}
}
