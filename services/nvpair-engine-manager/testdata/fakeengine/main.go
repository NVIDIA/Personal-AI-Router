// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command fake-engine is a tiny, pure-Go stand-in for a real inference
// engine, used by the engine-manager tests. It binds the loopback
// address given in OLLAMA_HOST (or FAKE_ADDR) and serves just enough to
// satisfy readiness/health probes and the bundled actions. Being pure
// Go, it compiles and runs on every target OS, so the lifecycle tests
// need no real engine, network, or installer.
//
// It lives under testdata/ so the module's own `go build ./...` and
// `go vet ./...` skip it; the tests build it explicitly in TestMain.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A tiny stateful model registry so list/pull/delete actions are
// observable across calls. Seeded with one model so existing
// list_models assertions still see a non-empty list. loaded tracks which
// of those models are "resident in memory" so the loaded_models endpoints
// (/api/ps, /api/v1/models) have observable, mutable state; a test drives
// it via /testctl/loaded. Both are guarded by modelsMu.
var (
	modelsMu sync.Mutex
	models   = map[string]bool{"llama3.2:1b": true}
	loaded   = map[string]bool{"llama3.2:1b": true}
	// launchModel is what --model named, which for an engine that takes a directory
	// rather than a name is a directory, not a pack. Only /health reports it.
	launchModel string
)

func modelNames() []string {
	modelsMu.Lock()
	defer modelsMu.Unlock()
	out := make([]string, 0, len(models))
	for n := range models {
		out = append(out, n)
	}
	return out
}

func loadedNames() []string {
	modelsMu.Lock()
	defer modelsMu.Unlock()
	out := make([]string, 0, len(loaded))
	for n := range loaded {
		out = append(out, n)
	}
	return out
}

func decodeBody(r *http.Request) map[string]any {
	var m map[string]any
	_ = json.NewDecoder(r.Body).Decode(&m)
	return m
}

func bstr(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

// recordInvocation appends one line to the file named by FAKE_RECORD_FILE, for a
// test that has to see which calls ran and in what order. Only the two CLI shapes a
// removal sequence uses are recorded — a pack listing and a removal — so the
// transcript holds that sequence rather than this process's every startup. When
// FAKE_RECORD_PORT names a port, each line says whether that port answered at the
// instant of the call, which is the question a delete that stops the engine first
// has to answer: was anything still serving the pack it was about to remove?
func recordInvocation() {
	path := os.Getenv("FAKE_RECORD_FILE")
	if path == "" || len(os.Args) < 2 {
		return
	}
	switch os.Args[1] {
	case "models", "remove":
	default:
		return
	}
	recordLine(path, "cmd "+strings.Join(os.Args[1:], " "))
}

func recordLine(path, line string) {
	if port := os.Getenv("FAKE_RECORD_PORT"); port != "" {
		line += " port=" + portAnswerState(port)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake-engine record "+path+": "+err.Error())
		return
	}
	defer file.Close()
	fmt.Fprintln(file, line)
}

// portAnswerState dials a port the way a caller would, so the record says what was
// true of that port at that moment rather than what the caller believed.
func portAnswerState(port string) string {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 500*time.Millisecond)
	if err != nil {
		return "quiet"
	}
	_ = conn.Close()
	return "answered"
}

// holdUntilSignaled stands in for the two ways an engine's port outlives the order
// to stop it: this process closes its listener and takes a beat to exit, or a
// process it started keeps answering on that port after it is gone. A removal that
// means the pack to be gone when it returns has to wait out the first and refuse
// the second, so a test chooses which one this engine does.
func holdUntilSignaled(ln net.Listener, drain time.Duration, holderPIDFile string) {
	go func() {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
		defer signal.Stop(signals)
		<-signals
		if path := os.Getenv("FAKE_RECORD_FILE"); path != "" {
			recordLine(path, "stop") // the order arrived; the listener is still up
		}
		port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		if holderPIDFile != "" {
			holder := exec.Command(os.Args[0], "holdport", port, holderPIDFile)
			detachFromProcessGroup(holder)
			if holder.Start() != nil {
				os.Exit(1)
			}
			_ = ln.Close()
			os.Exit(0)
		}
		_ = ln.Close() // the port stops answering here ...
		time.Sleep(drain)
		os.Exit(0) // ... and this process goes a beat later
	}()
}

// mustDuration reads FAKE_TERM_DRAIN, where an empty value means no drain at all:
// the helper, not this process, is what keeps the port answering.
func mustDuration(raw string) time.Duration {
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Fatalf("invalid FAKE_TERM_DRAIN %q: %v", raw, err)
	}
	return d
}

// holdPort answers on 127.0.0.1:<port> and writes its PID to pidfile once it has the
// port, so a test can stop it. It retries the bind because the listener it stands in
// for closes at about the same moment, and it gives up on its own after a minute so a
// test that forgets to stop it cannot wedge that port for the rest of the run.
func holdPort(port, pidFile string) {
	var ln net.Listener
	var err error
	for range 50 {
		if ln, err = net.Listen("tcp", "127.0.0.1:"+port); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		os.Exit(1)
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		os.Exit(1)
	}
	go func() {
		time.Sleep(time.Minute)
		os.Exit(0)
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	_ = http.Serve(ln, mux)
}

// reportDownloadProgress renders one `lms get` progress redraw at the
// percentage named in os.Args[2], in the CLI's own two-decimal shape.
func reportDownloadProgress() {
	if len(os.Args) < 3 {
		os.Exit(2)
	}
	percent, err := strconv.ParseFloat(os.Args[2], 64)
	if err != nil {
		os.Exit(2)
	}
	fmt.Printf("\r[====    ] %.2f%%", percent)
}

// writeAnnouncedPartial writes the partial file a transfer leaves and prints the
// download plan line `lms get` shows for it. The plan names the quantization
// the CLI chose, never the file, and that quantization is what lets a pull that
// pins none attribute the partial to itself. Here it is the part of the
// partial's name after its last hyphen.
func writeAnnouncedPartial(partial string) {
	name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(partial), "downloading_"), ".gguf.part")
	cut := strings.LastIndex(name, "-")
	if cut < 0 || os.MkdirAll(filepath.Dir(partial), 0o755) != nil || os.WriteFile(partial, []byte("partial"), 0o644) != nil {
		os.Exit(2)
	}
	fmt.Printf("\r ↓ To download: %s %s [GGUF] - 4.68 GB\x1b[0K\n", name[:cut], name[cut+1:])
}

// resolveLMSArtifact stands in for `lms get` resolving its argument before it
// downloads anything. A huggingface.co URL resolves, and so does a bare id
// under the hub/ owner, standing for an LM Studio Hub artifact such as
// qwen/qwen3-8b. Any other bare id is a Hugging Face repository the Hub does
// not have, and fails the way LM Studio fails it, so the runner falls back to
// the repository's URL as it does for a real community model.
func resolveLMSArtifact(arg string) {
	if strings.HasPrefix(arg, "https://huggingface.co/") || strings.HasPrefix(arg, "hub/") {
		return
	}
	fmt.Fprintf(os.Stderr, "Error: Failed to resolve artifact %q: The artifact does not exist or you do not have permission to read it\n", strings.ToLower(arg))
	os.Exit(1)
}

// downloadUntilInterrupted reports progress and then blocks until this process
// has been interrupted the given number of times, the way `lms get` waits
// while it downloads. A partial file named in os.Args[3] is written first, as a
// transfer under way would have, once the model in os.Args[4], if any,
// resolves. It listens for the interrupt before reporting: the caller cancels
// as soon as it reads progress, and an interrupt nothing is listening for ends
// the process before it can answer, which is what a CLI that exits without
// confirming looks like.
//
// When it waits for more than one interrupt, it writes a file named after the
// partial with ".missed" added once the first lands, for a test that must act
// only after the stop has begun.
func downloadUntilInterrupted(interrupts int) {
	if len(os.Args) > 4 {
		resolveLMSArtifact(os.Args[4])
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)
	if len(os.Args) > 3 {
		writeAnnouncedPartial(os.Args[3])
	}
	reportDownloadProgress()
	for i := range interrupts {
		<-signals
		if i == 0 && interrupts > 1 && len(os.Args) > 3 {
			_ = os.WriteFile(os.Args[3]+".missed", nil, 0600)
		}
	}
}

func main() {
	recordInvocation()
	// Installed and staged test executables each report their own release.
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if output, err := os.ReadFile(os.Args[0] + ".version-output"); err == nil {
			fmt.Fprint(os.Stderr, string(output))
			return
		}
		version, err := os.ReadFile(os.Args[0] + ".version")
		if err != nil {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "Warning: could not connect to a running Ollama instance")
		fmt.Fprintf(os.Stderr, "Warning: client version is %s\n", version)
		return
	}
	if _, err := os.Stat(os.Args[0] + ".fail-start"); err == nil {
		os.Exit(1)
	}
	if path := os.Getenv("PAIR_TEST_ENV_FILE"); path != "" {
		values := map[string]string{}
		for _, key := range []string{"OLLAMA_ORIGINS", "PAIR_TEST_LITERAL", "PAIR_TEST_EMPTY", "OLLAMA_HOST", "MODEL_ENDPOINT"} {
			values[key] = os.Getenv(key)
		}
		data, _ := json.Marshal(values)
		if os.WriteFile(path, data, 0600) != nil {
			os.Exit(2)
		}
	}
	// "--fail-launch", or a model named org/fails-to-load, stands in for a launch
	// the engine rejects, such as a model that does not fit in GPU memory.
	for _, arg := range os.Args[1:] {
		if arg == "--fail-metal-oom" || arg == "--metal-oom-before-wait" {
			// Captured vLLM-Metal warm-up diagnostic. The same Metal signature is
			// reported at https://github.com/ml-explore/mlx-examples/issues/481.
			fmt.Fprintln(os.Stderr, "RuntimeError: [METAL] Command buffer execution failed: Insufficient Memory (00000008:kIOGPUCommandBufferCallbackErrorOutOfMemory).")
			if arg == "--metal-oom-before-wait" {
				if err := os.WriteFile(os.Getenv("PAIR_TEST_STARTUP_MARKER"), []byte("ready"), 0o600); err != nil {
					os.Exit(2)
				}
				// Keep the child alive so cancellation, rather than an OOM exit,
				// is what ends this synthetic startup.
				time.Sleep(time.Hour)
				return
			}
			fmt.Fprintln(os.Stderr, "RuntimeError: Engine core initialization failed.")
			os.Exit(1)
		}
		if arg == "--fail-launch" || arg == "org/fails-to-load" {
			fmt.Fprintln(os.Stderr, "invalid launch", os.Args[1:])
			os.Exit(2)
		}
	}
	// Like vLLM, a server started with --model serves that one model and no
	// other.
	for i, arg := range os.Args[1:] {
		served, ok := strings.CutPrefix(arg, "--model=")
		if arg == "--model" && i+2 < len(os.Args) {
			served, ok = os.Args[i+2], true
		}
		if ok {
			models = map[string]bool{served: true}
			loaded = map[string]bool{served: true}
			launchModel = served
		}
	}
	// FAKE_SERVE_MODEL stands in for a server someone started on another model
	// than the saved launch arguments name, which PAIR then adopted.
	if served := os.Getenv("FAKE_SERVE_MODEL"); served != "" {
		models = map[string]bool{served: true}
		loaded = map[string]bool{served: true}
	}
	if path := os.Getenv("FAKE_START_LOG"); path != "" {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(2)
		}
		_ = json.NewEncoder(file).Encode(os.Args[1:])
		_ = file.Close()
	}
	// Subcommands used by command-mode + cmd-action tests. They run and
	// exit (no server), standing in for a daemon's control CLI.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		// The five download subcommands stand in for `lms get` and cover the
		// ways it can answer an interrupt. Each takes the percentage to report
		// so the caller owns that number and can assert on the same constant it
		// passed in, then optionally the partial file its transfer leaves.
		case "canceldownload", "downloadmissesfirstinterrupt": // answers the prompt and confirms the cancellation
			// The first interrupt can land while `lms get` is mid-redraw and
			// never reach the handler that prints the prompt, and then the
			// second is the one it answers.
			interrupts := 1
			if os.Args[1] == "downloadmissesfirstinterrupt" {
				interrupts = 2
			}
			downloadUntilInterrupted(interrupts)
			fmt.Fprint(os.Stderr, "Continue to download in the background? (Y/N): ")
			answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil || strings.TrimSpace(answer) != "n" {
				os.Exit(2)
			}
			fmt.Fprintln(os.Stderr, "Download canceled.")
			os.Exit(1)
		case "downloadcompletes": // finishes as the interrupt lands
			downloadUntilInterrupted(1)
			fmt.Fprintln(os.Stderr, "Download completed.")
			return
		case "downloadsilent": // exits without answering the prompt
			downloadUntilInterrupted(1)
			os.Exit(1)
		case "downloadignoresinterrupt": // never acknowledges, so it has to be killed
			// Take delivery of the interrupt and do nothing with it. Calling
			// signal.Ignore instead is worse than a no-op on Windows: the
			// runtime's console handler exits the process for an event no
			// receiver wants, which is the opposite of what this stands for.
			swallowed := make(chan os.Signal, 1)
			signal.Notify(swallowed, os.Interrupt)
			defer signal.Stop(swallowed)
			reportDownloadProgress()
			// Sleeping rather than blocking forever: a bare receive is the
			// runtime's deadlock condition, and that panic would exit the very
			// process this case needs to outlive its interrupt.
			time.Sleep(time.Hour)
			os.Exit(2)
		case "downloadleavesahelper": // stand in for an `lms get` that finishes
			// while a process it started keeps its output open, and write that
			// process's PID so the test can stop it.
			// args: downloadleavesahelper <percent> <pidfile>
			if len(os.Args) < 4 {
				os.Exit(2)
			}
			reportDownloadProgress()
			helper := exec.Command(os.Args[0], "holdoutput")
			helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
			if helper.Start() != nil || os.WriteFile(os.Args[3], []byte(strconv.Itoa(helper.Process.Pid)), 0o644) != nil {
				os.Exit(2)
			}
			fmt.Fprintln(os.Stderr, "Download completed.")
			return
		case "holdoutput": // the helper downloadleavesahelper starts
			time.Sleep(time.Minute)
			os.Exit(2)
		case "models": // stand in for `mtplx models --json`: which packs the cache holds
			// and in which directory each sits. /health below says which directory a
			// running server mapped, and the two have to be joined to know which pack
			// that is — hence a listing of its own, as the engine answers it.
			fmt.Println(os.Getenv("FAKE_PACK_ROWS"))
			return
		case "remove": // stand in for `mtplx remove <cache id> --yes --json`: it does the
			// removal and reports nothing. The line recordInvocation wrote on the way in
			// — with whether the engine's port was answering then — is what a test reads.
			return
		case "holdport": // keep answering on a port the engine that opened it has given up
			// args: holdport <port> <pidfile>
			if len(os.Args) < 4 {
				os.Exit(2)
			}
			holdPort(os.Args[2], os.Args[3])
			return
		case "listfrom": // stand in for `mtplx models --json` answering: print the
			// listing held in the named file and exit. This is a cache listing run as
			// a command rather than a request, with no shell between the two.
			// args: listfrom <bodyfile>
			if len(os.Args) < 3 {
				os.Exit(2)
			}
			body, err := os.ReadFile(os.Args[2])
			if err != nil {
				os.Exit(2)
			}
			os.Stdout.Write(body)
			return
		case "listleavesahelper": // stand in for `mtplx models --json` printing its
			// listing and exiting while a process it started keeps that output open.
			// args: listleavesahelper <bodyfile> <pidfile>
			if len(os.Args) < 4 {
				os.Exit(2)
			}
			body, err := os.ReadFile(os.Args[2])
			if err != nil {
				os.Exit(2)
			}
			helper := exec.Command(os.Args[0], "holdoutput")
			helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
			if helper.Start() != nil || os.WriteFile(os.Args[3], []byte(strconv.Itoa(helper.Process.Pid)), 0o644) != nil {
				os.Exit(2)
			}
			os.Stdout.Write(body)
			return
		case "daemon", "server":
			if strings.Join(os.Args[1:], " ") == "daemon status" {
				if data, err := os.ReadFile(os.Getenv("PAIR_TEST_LMS_STOP")); err == nil && string(data) == `["daemon","down"]` {
					fmt.Println("LM Studio is not running")
					return
				}
				fmt.Println(os.Getenv("PAIR_TEST_LMS_HOST"))
				return
			}
			if strings.Join(os.Args[1:], " ") == "daemon status --json" {
				if os.Getenv("PAIR_TEST_LMS_STATUS") == "command-error" {
					fmt.Fprintln(os.Stderr, "host status unavailable")
					os.Exit(1)
				}
				fmt.Println(os.Getenv("PAIR_TEST_LMS_STATUS"))
				return
			}
			data, err := json.Marshal(os.Args[1:])
			if err != nil || os.WriteFile(os.Getenv("PAIR_TEST_LMS_STOP"), data, 0o600) != nil {
				os.Exit(1)
			}
			return
		case "upgrade":
			// A staged llmster registers its new executable and waits for Enter on Windows.
			key, err := bufio.NewReader(os.Stdin).ReadByte()
			if err != nil || key != '\n' || strings.Join(os.Args[1:], " ") != "upgrade --channel=stable" {
				os.Exit(1)
			}
			if pointer := os.Getenv("PAIR_TEST_LLMSTER_POINTER"); pointer != "" {
				data, err := os.ReadFile(pointer + ".next")
				if err != nil || os.WriteFile(pointer, data, 0o600) != nil {
					os.Exit(1)
				}
			}
			return
		case "-I": // stand in for the memory probe's Python -I -c invocation
			// Distinct readings in the service and engine environments let a test
			// observe which environment the probe actually received.
			fmt.Println(os.Getenv("PAIR_TEST_MEMORY_READING"))
			return
		case "captureargs": // record exact argv for launch-text round-trip tests
			if len(os.Args) < 3 {
				os.Exit(2)
			}
			data, err := json.Marshal(os.Args[3:])
			if err != nil || os.WriteFile(os.Args[2], data, 0o600) != nil {
				os.Exit(1)
			}
			return
		case "touch": // write a marker file so a test can assert the command ran
			if len(os.Args) > 2 {
				_ = os.WriteFile(os.Args[2], []byte("ok"), 0o644)
			}
			return
		case "echo": // print args to stdout so a cmd-action can capture output
			fmt.Println(strings.Join(os.Args[2:], " "))
			return
		case "resolvesim": // stand in for `lms get`: succeed only for a Hugging
			// Face URL (and only when it doesn't name a "nope" repo), else emit
			// LM Studio's resolve-failure on stderr and exit non-zero. Lets a
			// cmd-action test exercise the lms-get Hub→Hugging-Face fallback.
			arg := ""
			if len(os.Args) > 2 {
				arg = os.Args[2]
			}
			if strings.HasPrefix(arg, "https://huggingface.co/") && !strings.Contains(arg, "nope") {
				fmt.Println("downloaded " + arg)
				return
			}
			fmt.Fprintf(os.Stderr, "Error: Failed to resolve artifact %q: The artifact does not exist or you do not have permission to read it\n", strings.ToLower(arg))
			os.Exit(1)
		case "failoncethentouch": // fail the first call, then write a marker — for stop-retry tests
			// args: failoncethentouch <attemptfile> <marker>
			if len(os.Args) < 4 {
				os.Exit(2)
			}
			if _, err := os.Stat(os.Args[2]); err != nil {
				_ = os.WriteFile(os.Args[2], []byte("1"), 0o644)
				os.Exit(1)
			}
			_ = os.WriteFile(os.Args[3], []byte("ok"), 0o644)
			return
		case "noserve": // run but never bind — used to test readiness timeout
			time.Sleep(time.Hour)
			return
		case "failmark": // append a byte then exit non-zero — for uninstall-retry tests
			if len(os.Args) > 2 {
				if f, err := os.OpenFile(os.Args[2], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
					_, _ = f.WriteString("x")
					_ = f.Close()
				}
			}
			os.Exit(1)
		case "downloadsim": // stand in for a flaky `lms get`: emit LM Studio's
			// transient "Download failed: Timed-out" on the first <fails>
			// invocations (counted in a file), then succeed — so a test can
			// prove the runner resumes a transient download in place.
			// args: downloadsim <counterfile> <fails> <model...>
			if len(os.Args) < 4 {
				fmt.Fprintln(os.Stderr, "downloadsim: need <counterfile> <fails>")
				os.Exit(2)
			}
			counterFile := os.Args[2]
			n := 1
			if b, err := os.ReadFile(counterFile); err == nil {
				if prev, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					n = prev + 1
				}
			}
			_ = os.WriteFile(counterFile, []byte(strconv.Itoa(n)), 0o644)
			if fails, _ := strconv.Atoi(os.Args[3]); n <= fails {
				fmt.Fprintln(os.Stderr, "Error: Download failed: Timed-out. Please try to resume. - You can try to resume the download within LM Studio.")
				os.Exit(1)
			}
			fmt.Println("downloaded")
			return
		case "downloadstalls": // stand in for an `lms get` whose transfer times
			// out: write the partial file its plan announces, the way a real
			// download leaves one, then fail with LM Studio's transient
			// "Download failed" so the runner waits to resume it.
			// args: downloadstalls <partial> <model...>
			if len(os.Args) < 3 {
				fmt.Fprintln(os.Stderr, "downloadstalls: need <partial>")
				os.Exit(2)
			}
			if len(os.Args) > 3 {
				resolveLMSArtifact(os.Args[3])
			}
			writeAnnouncedPartial(os.Args[2])
			fmt.Fprintln(os.Stderr, "Error: Download failed: Timed-out. Please try to resume. - You can try to resume the download within LM Studio.")
			os.Exit(1)
		}
	}

	addr := os.Getenv("FAKE_ADDR")
	if addr == "" {
		addr = strings.TrimPrefix(os.Getenv("OLLAMA_HOST"), "http://")
	}
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	if path := os.Getenv("FAKE_PID_FILE"); path != "" {
		if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
			log.Fatalf("write FAKE_PID_FILE %q: %v", path, err)
		}
	}
	if raw := os.Getenv("FAKE_START_DELAY"); raw != "" {
		delay, err := time.ParseDuration(raw)
		if err != nil {
			log.Fatalf("invalid FAKE_START_DELAY %q: %v", raw, err)
		}
		time.Sleep(delay)
	}
	// Tests release startup explicitly rather than racing a fixed delay.
	if gate := os.Getenv("FAKE_START_GATE"); gate != "" {
		if err := os.WriteFile(gate+".waiting", nil, 0o600); err != nil {
			log.Fatal(err)
		}
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			} else if !os.IsNotExist(err) {
				log.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// MTPLX answers /health with the directory it loaded its model from — for it the
	// only spelling that says which cache the pack sits in — and PAIR joins that to the
	// engine's own listing to work out which pack a running server holds. An engine
	// launched by name has no directory to report, so it reports none.
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "model_path": launchModel})
	})
	// Ollama-shape model API (stateful).
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		ms := make([]map[string]string, 0)
		for _, n := range modelNames() {
			ms = append(ms, map[string]string{"name": n, "model": n})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": ms})
	})
	mux.HandleFunc("/api/pull", func(w http.ResponseWriter, r *http.Request) {
		if n := bstr(decodeBody(r), "name"); n != "" {
			modelsMu.Lock()
			models[n] = true
			modelsMu.Unlock()
		}
		// Stream Ollama-shape NDJSON status frames (a manifest line, two
		// download frames carrying total/completed so the streaming pull path
		// can compute a percentage, then a terminal success) so the
		// engine:pull-progress path has real frames to relay. A buffered
		// engine:action reader tolerates this too (it just concatenates).
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, _ := w.(http.Flusher)
		for _, line := range []string{
			`{"status":"pulling manifest"}`,
			`{"status":"pulling","total":100,"completed":40}`,
			`{"status":"pulling","total":100,"completed":100}`,
			`{"status":"success"}`,
		} {
			_, _ = w.Write([]byte(line + "\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	mux.HandleFunc("/api/delete", func(w http.ResponseWriter, r *http.Request) {
		if n := bstr(decodeBody(r), "name"); n != "" {
			modelsMu.Lock()
			delete(models, n)
			modelsMu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/generate", func(w http.ResponseWriter, r *http.Request) {
		b := decodeBody(r)
		model := bstr(b, "model")
		w.Header().Set("Content-Type", "application/json")
		if keep, ok := b["keep_alive"]; ok {
			if n, ok := keep.(float64); ok && n == 0 && model != "" {
				modelsMu.Lock()
				delete(loaded, model)
				modelsMu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model":       model,
					"response":    "",
					"done":        true,
					"done_reason": "unload",
				})
				return
			}
		}
		if model != "" && bstr(b, "prompt") == "" {
			modelsMu.Lock()
			loaded[model] = true
			modelsMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":       model,
				"response":    "",
				"done":        true,
				"done_reason": "load",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": model, "response": "ack:" + bstr(b, "prompt"), "done": true})
	})
	// Ollama-shape loaded-models API: /api/ps lists only resident models (every
	// row is loaded), mirroring the real endpoint's {models:[{name,size_vram,
	// expires_at}]} shape.
	mux.HandleFunc("/api/ps", func(w http.ResponseWriter, r *http.Request) {
		ms := make([]map[string]any, 0)
		for _, n := range loadedNames() {
			ms = append(ms, map[string]any{"name": n, "model": n, "size_vram": 1712345088, "expires_at": "2026-01-01T00:00:00Z"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": ms})
	})
	// LM Studio-shape (OpenAI-compatible). Each row also carries vLLM's root
	// (the model it loaded). FAKE_SERVED_MODEL_NAME stands in for vLLM's
	// --served-model-name: the id becomes that alias while root keeps the model.
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		data := make([]map[string]string, 0)
		for _, n := range modelNames() {
			id := n
			if alias := os.Getenv("FAKE_SERVED_MODEL_NAME"); alias != "" {
				id = alias
			}
			data = append(data, map[string]string{"id": id, "root": n, "object": "model"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	})
	// LM Studio native REST v1 models API: /api/v1/models lists every model with
	// a loaded_instances array, so the loaded_models nonempty-array row filter
	// has something to match on.
	mux.HandleFunc("/api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		modelsMu.Lock()
		data := make([]map[string]any, 0, len(models))
		for n := range models {
			instances := []any{}
			if loaded[n] {
				instances = []any{map[string]any{"id": n, "config": map[string]any{}}}
			}
			data = append(data, map[string]any{"key": n, "type": "llm", "loaded_instances": instances})
		}
		modelsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": data})
	})
	// Test-control: replace the loaded set wholesale from {"names":[...]} so a
	// test can simulate a load, an unload, or a TTL eviction without a real
	// engine. Not part of any engine's real API.
	mux.HandleFunc("/testctl/loaded", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Names []string `json:"names"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		modelsMu.Lock()
		loaded = make(map[string]bool, len(body.Names))
		for _, n := range body.Names {
			loaded[n] = true
		}
		modelsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		b := decodeBody(r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"model": bstr(b, "model"), "object": "chat.completion",
			"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}}})
	})
	mux.HandleFunc("/api/error", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("/exit", func(w http.ResponseWriter, r *http.Request) {
		os.Exit(1) // simulate an unexpected engine crash
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("fake-engine listen %s: %v", addr, err)
	}
	// FAKE_TERM_DRAIN is how long this process keeps running after its listener has
	// gone; FAKE_TERM_HOLDER_PID hands the port to a helper that outlives the
	// process. Each is a way a port can still answer after a stop looked done.
	if drain, holderPID := os.Getenv("FAKE_TERM_DRAIN"), os.Getenv("FAKE_TERM_HOLDER_PID"); drain != "" || holderPID != "" {
		holdUntilSignaled(ln, mustDuration(drain), holderPID)
	}
	fmt.Fprintf(os.Stderr, "fake-engine listening on %s\n", ln.Addr())
	if err := http.Serve(ln, mux); err != nil {
		log.Fatalf("fake-engine serve: %v", err)
	}
}
