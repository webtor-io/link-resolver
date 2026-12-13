package services

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestFakeDriver is the engine of these tests: the test binary run again
// with "-- <mode>". In a normal run it has no arguments and returns at once.
func TestFakeDriver(t *testing.T) {
	if len(flag.Args()) != 1 {
		return
	}
	var req engineRequest
	_ = json.NewDecoder(os.Stdin).Decode(&req)
	reply := func(r engineReply) {
		b, _ := json.Marshal(r)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	switch flag.Arg(0) {
	case "echo":
		reply(engineReply{Entries: []engineEntry{{
			URL:   req.URL,
			Title: strings.Join([]string{strings.Join(req.Extractors, ","), req.UA, req.Proxy, req.Fmt}, "|"),
			Desc:  strings.Join(os.Args, " "),
		}}})
	case "env":
		var names []string
		for _, kv := range os.Environ() {
			names = append(names, strings.SplitN(kv, "=", 2)[0])
		}
		slices.Sort(names)
		reply(engineReply{Extractors: names})
	case "sleep":
		time.Sleep(time.Minute)
	case "spawn": // a process of its own, whose pid goes to the file req.URL names
		c := exec.Command(os.Args[0], "-test.run=^TestFakeDriver$", "--", "sleep")
		if c.Start() == nil {
			_ = os.WriteFile(req.URL, []byte(strconv.Itoa(c.Process.Pid)), 0o600)
		}
		time.Sleep(time.Minute)
	case "garbage":
		fmt.Println("not json")
	case "exit":
		os.Exit(3)
	case "unknown":
		reply(engineReply{Class: "remved", Status: 404})
	case "reason": // the reason req.Fmt names
		reply(engineReply{Class: classUnsupported, Reason: req.Fmt})
	case "big":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), 2<<20))
	case "noisy":
		fmt.Println("[download] noise")
		fmt.Println(`{"class": "broken", "exc": "noise"}`)
		reply(engineReply{Entries: []engineEntry{{ID: "abc123"}}})
	}
	os.Exit(0)
}

func fakeEngine(mode string) *engine {
	return newEngine([]string{os.Args[0], "-test.run=^TestFakeDriver$", "--", mode})
}

var testEngineRequest = engineRequest{
	URL:        "https://video.example.org/p/abc123",
	Extractors: []string{"examplevideo"},
	UA:         "honest",
	Proxy:      "http://127.0.0.1:1",
}

func TestEngineRequestOnStdin(t *testing.T) {
	r := fakeEngine("echo").run(context.Background(), testEngineRequest)
	if r.Class != "" || len(r.Entries) != 1 {
		t.Fatalf("reply %+v", r)
	}
	e := r.Entries[0]
	if e.URL != testEngineRequest.URL {
		t.Errorf("url %q", e.URL)
	}
	if want := "examplevideo|honest|http://127.0.0.1:1|"; e.Title != want {
		t.Errorf("request %q, want %q", e.Title, want)
	}
	if strings.Contains(e.Desc, "example.org") {
		t.Errorf("the address is in the engine arguments: %q", e.Desc)
	}
}

func TestEngineEnvIsMinimal(t *testing.T) {
	t.Setenv("TORRENT_STORE_SERVICE_HOST", "10.0.0.1")
	r := fakeEngine("env").run(context.Background(), testEngineRequest)
	if want := []string{"HOME", "LANG", "PATH", "YTDLP_NO_PLUGINS"}; !slices.Equal(r.Extractors, want) {
		t.Errorf("engine environment %v, want %v (reply %+v)", r.Extractors, want, r)
	}
}

func TestEngineCeiling(t *testing.T) {
	e := fakeEngine("sleep")
	e.timeout = 200 * time.Millisecond
	start := time.Now()
	r := e.run(context.Background(), testEngineRequest)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("run took %v", d)
	}
	if r.Class != classTimeout {
		t.Errorf("reply %+v, want class %q", r, classTimeout)
	}
}

// TestEngineCeilingKillsGroup: past the ceiling a process the engine spawned
// dies with it (ruling R27).
func TestEngineCeilingKillsGroup(t *testing.T) {
	e := fakeEngine("spawn")
	e.timeout = time.Second
	req := testEngineRequest
	req.URL = filepath.Join(t.TempDir(), "pid")
	if r := e.run(context.Background(), req); r.Class != classTimeout {
		t.Fatalf("reply %+v, want class %q", r, classTimeout)
	}
	b, err := os.ReadFile(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the engine's child outlived the ceiling")
		}
	}
}

func TestEngineParentCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	r := fakeEngine("sleep").run(ctx, testEngineRequest)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("run took %v", d)
	}
	if r.Class != classBroken || r.Exc != "canceled" {
		t.Errorf("reply %+v, want broken/canceled", r)
	}
}

func TestEngineBroken(t *testing.T) {
	for mode, exc := range map[string]string{"garbage": "driver", "exit": "driver", "big": "output", "unknown": "class"} {
		t.Run(mode, func(t *testing.T) {
			r := fakeEngine(mode).run(context.Background(), testEngineRequest)
			if r.Class != classBroken || r.Exc != exc {
				t.Errorf("reply %+v, want broken/%s", r, exc)
			}
		})
	}
}

// TestEngineReason: a reason outside the driver's vocabulary, such as text
// with the address, is dropped; the class stays.
func TestEngineReason(t *testing.T) {
	for reason, want := range map[string]string{
		whyNoExtractor: whyNoExtractor, whyNoResult: whyNoResult, whyNoVideo: whyNoVideo, "": "",
		"unsupported url: https://video.example.org/p/abc123": "", whyNoRule: "",
	} {
		t.Run(reason, func(t *testing.T) {
			req := testEngineRequest
			req.Fmt = reason
			r := fakeEngine("reason").run(context.Background(), req)
			if r.Class != classUnsupported || r.Reason != want {
				t.Errorf("reply %+v, want unsupported/%q", r, want)
			}
		})
	}
}

func TestEngineNoisyStdout(t *testing.T) {
	r := fakeEngine("noisy").run(context.Background(), testEngineRequest)
	if r.Class != "" || len(r.Entries) != 1 || r.Entries[0].ID != "abc123" {
		t.Errorf("reply %+v, want the last line's entry", r)
	}
}
