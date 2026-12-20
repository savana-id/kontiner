package podnet

import (
	"net"
	"os"
	"strconv"
	"testing"
)

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o644) }

func itoa(n int) string { return strconv.Itoa(n) }

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// freeNodePort is a free port in the NodePort range.
func freeNodePort(t *testing.T) int {
	t.Helper()
	for port := NodePortMin; port <= NodePortMax; port++ {
		if ln, err := net.Listen("tcp", "127.0.0.1:"+itoa(port)); err == nil {
			ln.Close()
			return port
		}
	}
	t.Fatal("no free NodePort")
	return 0
}
