package uploads

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

type session struct {
	*Uploads
	mu      sync.Mutex
	refused []string
}

func open(t *testing.T) *Folder {
	t.Helper()
	path := t.TempDir()
	os.WriteFile(path+"/left.part", []byte("from before"), 0o600)
	folder, err := Open(path, &texts.Texts{})
	if err != nil {
		t.Fatal(err)
	}
	return folder
}

func (f *Folder) session(device string) *session {
	s := &session{}
	s.Uploads = f.Of(device, func(stream uint32, why *rpc.Error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.refused = append(s.refused, fmt.Sprint(stream, " ", why.Code, " ", why.Message))
	})
	return s
}

func (s *session) wants(t *testing.T, want ...string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Equal(s.refused, want) {
		t.Errorf("refused %q, not %q", s.refused, want)
	}
	s.refused = nil
}

// isEmpty tells that nothing is kept, on disk or of what a device may have.
func (f *Folder) isEmpty(t *testing.T) {
	t.Helper()
	files, err := os.ReadDir(f.path)
	if err != nil || len(files) != 0 || len(f.count) != 0 {
		t.Errorf("keeps %v of %v, %v", files, f.count, err)
	}
}

func number(n int) js.Value { return js.Value(js.Stringify(n)) }

func TestUpload(t *testing.T) {
	folder := open(t)
	folder.isEmpty(t)
	s := folder.session("a")
	s.Open(number(1), number(6))
	s.Bytes(1, []byte("abc"))
	upload, failed := s.Claim(number(1))
	if failed != nil || upload.Here() {
		t.Fatal(failed)
	}
	if _, failed := s.Claim(number(1)); failed == nil {
		t.Error("an upload is taken twice")
	}
	go func() {
		s.Bytes(1, []byte("def"))
		s.End(1)
		s.Cancel(1) // Too late.
	}()
	data, size, failed := upload.Read(t.Context())
	if failed != nil {
		t.Fatal(failed)
	}
	if text, _ := io.ReadAll(data); string(text) != "abcdef" || size != 6 {
		t.Errorf("read %q of %d", text, size)
	}
	upload.Release()
	folder.isEmpty(t)
}

func TestRefusesWhatIsNoUpload(t *testing.T) {
	folder := open(t)
	s := folder.session("a")
	for _, id := range []string{"0", "2", "-1", "1.5", `"1"`, "null", "4294967297"} {
		if s.Open(js.Value(id), number(1)) {
			t.Errorf("stream %s opens", id)
		}
	}
	if !s.Open(number(3), number(1)) || s.Open(number(3), number(1)) || s.Open(number(1), number(1)) {
		t.Error("the ids of streams do not grow")
	}
	s.Bytes(3, []byte("ab"))
	s.Open(number(5), number(-1))
	s.Open(number(7), number(mostBytes+1))
	s.Open(number(9), number(2))
	s.Bytes(9, []byte("a"))
	s.End(9)
	s.Bytes(11, []byte("nobody's"))
	s.End(11)
	s.wants(t, "3 invalid_params Upload 3 carried more than its 1 bytes", "5 invalid_params Upload 5 has no size in bytes",
		"7 invalid_params remote.uploadTooLarge", "9 invalid_params Upload 9 ended after 1 of its 2 bytes")
	for _, id := range []string{"3", "9", "13", "-3", "4294967299", `"3"`} {
		if _, failed := s.Claim(js.Value(id)); failed == nil {
			t.Errorf("stream %s is an upload", id)
		}
	}
	folder.isEmpty(t)
}

// What a device may have counts over all its sessions, as it can open as many as it likes.
func TestKeepsNoMoreThanADeviceMayHave(t *testing.T) {
	folder := open(t)
	one, two, other := folder.session("a"), folder.session("a"), folder.session("b")
	for i := range mostAtOnce {
		[]*session{one, two}[i%2].Open(number(2*i+1), number(1))
	}
	two.Open(number(101), number(1))
	two.wants(t, "101 busy remote.uploadsBusy")
	other.Open(number(1), number(1))
	other.wants(t)
	one.Close()
	two.Open(number(103), number(1))
	two.wants(t)
	two.Close()
	other.Close()
	// One that opens as its session ends stays no longer.
	other.Open(number(3), number(1))
	folder.isEmpty(t)
}

func TestUploadsDoNotWaitForEver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		folder := open(t)
		s := folder.session("a")
		s.Open(number(1), number(2))
		s.Open(number(3), number(1))
		s.Bytes(3, []byte("a"))
		s.End(3)
		s.Open(number(5), number(1))
		s.Bytes(5, []byte("a"))
		s.End(5)
		named, _ := s.Claim(number(5))
		time.Sleep(idle - time.Second)
		s.Bytes(1, []byte("a"))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		s.wants(t, "3 invalid_params remote.uploadUnclaimed")
		time.Sleep(idle)
		synctest.Wait()
		s.wants(t, "1 invalid_params remote.uploadStalled")
		named.Release() // However long its request took.
		folder.isEmpty(t)
	})
}

func TestALostConnectionKeepsTheWholeUploads(t *testing.T) {
	folder := open(t)
	s := folder.session("a")
	s.Open(number(1), number(1))
	s.Bytes(1, []byte("a"))
	s.End(1)
	s.Open(number(3), number(2))
	half, _ := s.Claim(number(3))
	s.DropUnfinished()
	if _, _, failed := half.Read(t.Context()); failed == nil || !strings.Contains(failed.Message, "connectionEnded") {
		t.Errorf("a request reads half an upload: %v", failed)
	}
	if whole, failed := s.Claim(number(1)); failed != nil {
		t.Error(failed)
	} else {
		whole.Release()
	}
	folder.isEmpty(t)
}
