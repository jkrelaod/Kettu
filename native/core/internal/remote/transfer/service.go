package transfer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/disk"
	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

// Service answers the streams that devices open for files.
type Service struct {
	// Texts are what users read.
	Texts *texts.Texts
	// Inbox are the settings of the inbox now.
	Inbox func() Inbox
	// Ask asks whoever sits at this computer whether to take a file, and gives up with its context.
	// Without it a file that has to be asked about is declined.
	Ask func(ctx context.Context, offer Offer, device devices.Device) bool
	// Received hears of each file the inbox got.
	Received func(Received)
	Log      func(level, text string)

	// Patience is how long an answer may take, two minutes unless set, and Free how much room is left
	// where a folder is.
	Patience time.Duration
	Free     func(folder string) uint64

	mu sync.Mutex
	// active are the offers that are being received, and sending how many of a device's.
	active  map[string]bool
	sending map[string]int
	recent  []Received
}

// Inbox are the settings of the folder that devices send files to.
type Inbox struct {
	// Folder is empty for the one everybody has.
	Folder string
	// Ask is set when somebody is asked about each file.
	Ask bool
	// Spare is how much room has to be left on the disk.
	Spare int64
}

// Path is where the inbox is.
func (i Inbox) Path() string {
	if folder := js.Trim(i.Folder); folder != "" {
		return folder
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Downloads", "Kettu Drop")
}

// Offer is a file that a device wants to send.
type Offer struct {
	ID   string `json:"transferId"`
	Name string `json:"filename"`
	Size int64  `json:"sizeBytes"`
	Sum  string `json:"sha256"`
	Type string `json:"mimeType,omitzero"`
}

// patience is how long a device waits for a file it sends to be taken.
const patience = 2 * time.Minute

// verdict is what became of a question.
type verdict int

const (
	yes verdict = iota
	no
	over // The device gave up, so that nobody needs the answer.
)

// ask asks about an offer, for as long as the device waits for it. No answer in time is a no.
func (s *Service) ask(stream *lane.Stream, offer Offer, device devices.Device) verdict {
	wait := s.Patience
	if wait == 0 {
		wait = patience
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	go func() {
		select {
		case <-stream.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	taken := s.Ask(ctx, offer, device)
	select {
	case <-stream.Done():
		return over
	default:
	}
	if !taken {
		return no
	}
	return yes
}

// allowed asks about an offer when that has to be, and tells the device of a no.
func (s *Service) allowed(stream *lane.Stream, offer Offer, device devices.Device) bool {
	if s.Ask == nil {
		finish(stream, refused{Code: "declined", Message: "Host requires confirmation for inbox transfers"})
		return false
	}
	answer := s.ask(stream, offer, device)
	if answer == no {
		finish(stream, refused{Code: "declined", Message: "Inbox transfer declined or timed out"})
	}
	return answer == yes
}

func (s *Service) free(folder string) uint64 {
	if s.Free != nil {
		return s.Free(folder)
	}
	return disk.FreeSpace(folder)
}

func text(value js.Value) string {
	text, _ := value.String()
	return text
}

// count is a number of bytes, or -1 for anything else.
func count(value js.Value) int64 {
	if n, ok := value.SafeInteger(); ok && n >= 0 {
		return n
	}
	return -1
}

func invalid(message string) *rpc.Error { return &rpc.Error{Code: "invalid_params", Message: message} }

// isSum tells whether a text is a SHA-256 in hex.
func isSum(text string) bool {
	return len(text) == 64 && strings.Trim(text, "0123456789abcdefABCDEF") == ""
}
