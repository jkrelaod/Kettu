// Package vectors reads the test vectors that every implementation of the remote protocol is
// checked against. They lie with the TypeScript one, in src/shared/remote.
package vectors

import (
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// Read fills into from the vectors of this name, such as "noise".
func Read(t *testing.T, name string, into any) {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	file := filepath.Join(filepath.Dir(here), "../../../../../src/shared/remote", name+"-vectors.json")
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(text, into, js.Lenient, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
}

// Hex are bytes written in hexadecimal.
type Hex []byte

func (h *Hex) UnmarshalText(text []byte) (err error) {
	*h, err = hex.DecodeString(string(text))
	return err
}
