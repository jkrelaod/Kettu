package forward

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNamesProgramsWithoutWhatTheyWereStartedWith(t *testing.T) {
	for text, want := range map[string]string{
		"/usr/local/bin/node vite --token=SECRET": "node",
		`C:\Tools\node.exe --secret`:              "node.exe",
		`node\x20--secret=leak`:                   "node",
		"  python3\n":                             "python3",
		`a\x07b`:                                  "ab",
		"":                                        "",
		" ":                                       "",
		"bin/":                                    "",
		strings.Repeat("ä", 70):                   strings.Repeat("ä", 64),
	} {
		if got := programOf(text); got != want {
			t.Errorf("%q is %q, not %q", text, got, want)
		}
	}
}

func TestFindsServersOfThisComputer(t *testing.T) {
	if _, err := os.Stat("/usr/sbin/lsof"); runtime.GOOS == "darwin" && err != nil {
		t.Skip("no lsof")
	}
	want := map[Port]bool{}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimSuffix(filepath.Base(program), ".exe")
	for _, host := range []string{"127.0.0.1", "::1"} {
		listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			t.Log(err)
			continue
		}
		defer listener.Close()
		want[Port{Host: host, Port: listener.Addr().(*net.TCPAddr).Port}] = true
	}
	all, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer all.Close()
	found, err := listening(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range found {
		got := programOf(port.Process)
		port.Process = ""
		if want[port] && (got == "" || !strings.HasPrefix(name, got)) {
			t.Errorf("the server at %s:%d is %q, not %q", port.Host, port.Port, got, name)
		}
		if port.Port == all.Addr().(*net.TCPAddr).Port {
			t.Errorf("finds the server for all at %s", port.Host)
		}
		delete(want, port)
	}
	if len(want) > 0 {
		t.Errorf("misses %v among %v", want, found)
	}
}
