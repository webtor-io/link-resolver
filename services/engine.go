package services

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"github.com/pkg/errors"
)

// engineTimeout is the ceiling of one engine run; past it the process is
// killed and the call gets classTimeout.
const engineTimeout = 30 * time.Second

// engineOutputMax caps what the engine may write to stdout.
const engineOutputMax = 1 << 20

// engineEnv is the whole environment of the engine: nothing of the pod's
// (service addresses, credentials) reaches it.
var engineEnv = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/nonexistent", "LANG=C.UTF-8", "YTDLP_NO_PLUGINS=1"}

// engineRequest goes to the driver on stdin, never in its arguments.
type engineRequest struct {
	Op         string   `json:"op,omitempty"` // "" extract | "version" | "extractors"
	URL        string   `json:"url"`
	Extractors []string `json:"extractors"` // names as the rule lists them; the driver escapes them
	UA         string   `json:"ua"`         // "honest" | "default"
	Proxy      string   `json:"proxy"`
	Fmt        string   `json:"fmt"`            // "": Resolve's selector; else Locate's format_id
	Gone       []string `json:"gone,omitempty"` // the rule's markers of a post that is not there
}

// engineEntry is one record of the post as the engine gave it.
type engineEntry struct {
	ID         string            `json:"id"`
	DisplayID  string            `json:"display_id"`
	ChannelID  string            `json:"channel_id"`
	UploaderID string            `json:"uploader_id"`
	WebpageURL string            `json:"webpage_url"`
	Title      string            `json:"title"`
	Desc       string            `json:"description"`
	Duration   float64           `json:"duration"`
	FormatID   string            `json:"format_id"`
	URL        string            `json:"url"`
	Ext        string            `json:"ext"`
	Protocol   string            `json:"protocol"`
	Headers    map[string]string `json:"headers"`
	Cookie     string            `json:"cookie"`
	Thumb      string            `json:"thumbnail"`
}

// engineReply is the driver's answer: entries, or a refusal class.
type engineReply struct {
	Class      string        `json:"class"` // "" on success
	Status     int           `json:"status"`
	Exc        string        `json:"exc"`    // type name of the root cause, no text
	Reason     string        `json:"reason"` // of an unsupported reply, one of engineReasons
	Set        bool          `json:"set"`
	Entries    []engineEntry `json:"entries"`
	Version    string        `json:"version"`
	CA         int           `json:"ca"`
	Extractors []string      `json:"extractors"`
}

// engine runs one driver process per call.
type engine struct {
	argv    []string
	timeout time.Duration
}

func newEngine(argv []string) *engine {
	return &engine{argv: argv, timeout: engineTimeout}
}

// run never fails: whatever goes wrong comes back as a class. The engine's
// stderr is dropped, since its messages carry the request address.
func (e *engine) run(ctx context.Context, req engineRequest) engineReply {
	in, err := json.Marshal(req)
	if err != nil {
		return engineReply{Class: classBroken, Exc: "request"}
	}
	cctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, e.argv[0], e.argv[1:]...)
	// A group of its own, killed whole past the ceiling: a process the engine
	// spawned does not outlive it (ruling R27).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Env = engineEnv
	cmd.Stdin = bytes.NewReader(in)
	out := &cappedBuffer{}
	cmd.Stdout = out
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		switch {
		case ctx.Err() != nil:
			return engineReply{Class: classBroken, Exc: "canceled"}
		case cctx.Err() != nil:
			return engineReply{Class: classTimeout}
		case out.over:
			return engineReply{Class: classBroken, Exc: "output"}
		}
	}
	// The reply is the last line: the engine may print before it.
	line := bytes.TrimSpace(out.buf.Bytes())
	if i := bytes.LastIndexByte(line, '\n'); i >= 0 {
		line = line[i+1:]
	}
	var r engineReply
	if err := json.Unmarshal(line, &r); err != nil {
		return engineReply{Class: classBroken, Exc: "driver"}
	}
	// A class outside the vocabulary would reach the callers and a metric
	// label unmapped.
	if r.Class != "" && !slices.Contains(classes, r.Class) {
		return engineReply{Class: classBroken, Exc: "class"}
	}
	// The reason reaches a log line: only a word of the driver's vocabulary.
	if !slices.Contains(engineReasons, r.Reason) {
		r.Reason = ""
	}
	return r
}

// cappedBuffer fails a write past engineOutputMax, which closes the engine's
// stdout. The buffer is a field, not embedded: an embedded bytes.Buffer
// would hand io.Copy its ReadFrom and skip the cap.
type cappedBuffer struct {
	buf  bytes.Buffer
	over bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > engineOutputMax {
		b.over = true
		return 0, errors.New("engine output over the limit")
	}
	return b.buf.Write(p)
}
