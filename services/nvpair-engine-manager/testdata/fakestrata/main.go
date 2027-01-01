// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command fake-strata stands in for Strata's CLI in the engine-manager
// tests. It honours the contract the bundled strata.json pins: `launch`
// brings up an HTTP server on the requested port and exits immediately,
// like Strata's daemonizer; `launch --stop --preset NAME` stops that one
// launch and a bare `launch --stop` stops every launch on the machine,
// which is why PAIR always names its own; `models list
// --output json` prints the recorded run configs, which needs no running
// server; and `install --family f --model m --yes` records a model
// without serving. The served model id is the placeholder lower(family-
// model) where Strata would report a run-config tag such as
// "qwen3.8-flash-next-q2_0". State lives under $HOME/.fake-strata so a
// test that redirects HOME sees an isolated install. `host` stands in for
// the desktop app in front of these launches: it announces a keyless gateway
// as `GATEWAY <port>`, launches a keyed instance itself, and its argv carries
// the --script marker PAIR matches to find the host process.
//
// Detachment is platform-specific and lives in detach_unix.go and
// detach_windows.go. It sits under testdata/ so the module's own
// `go build ./...` and `go vet ./...` skip it; the tests build it explicitly.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

func stateDir() string { return filepath.Join(os.Getenv("HOME"), ".fake-strata") }

// running-<preset>.json is the fake's stand-in for Strata's per-instance
// runtime record: it says which port a named launch is serving on, which is how
// `launch --stop` finds the server to stop. One file per preset is what makes
// `--stop --preset NAME` address exactly one launch.
func statePathFor(preset string) string {
	return filepath.Join(stateDir(), "running-"+preset+".json")
}

func statePathGlob() string { return filepath.Join(stateDir(), "running-*.json") }

// readyPathFor is the fake's stand-in for Strata's per-instance ready record:
// unlike the running file, which only lets `launch --stop` find a server, the
// ready record mirrors the real fields Strata writes — bound_port, pid, and
// model_id — because those are what PAIR reads to adopt a GUI-launched
// instance and to tie it back to the desktop app host that started it.
func readyPathFor(preset string) string {
	return filepath.Join(stateDir(), "ready-"+preset+".json")
}

// unnamedPreset names the launch a `strata launch` without --save-preset
// creates. Real Strata derives it from the model it serves; one fixed name is
// enough here because what the tests exercise is that a preset-named stop
// reaches one launch and a bare stop reaches every launch.
const unnamedPreset = "unnamed"

func presetOf(args []string) string {
	// A launch names itself with --save-preset; the server it detaches is
	// handed that name as --preset, which is how `serve` knows which state
	// file belongs to it.
	for _, flag := range []string{"--preset", "--save-preset"} {
		if preset := flagValue(args, flag); preset != "" {
			return preset
		}
	}
	return unnamedPreset
}
func modelsPath() string { return filepath.Join(stateDir(), "models.json") }

type runningState struct {
	Port int    `json:"port"`
	Name string `json:"name"`
}

// modelRow is one saved run config. Status stands in for whether the files that
// config names are on this computer: Strata reports it per row as
// component_status, and a config whose weights were deleted keeps its id while
// reporting itself incomplete.
type modelRow struct {
	Name   string `json:"name"`
	Status string `json:"status,omitempty"`
}

func readModels() []modelRow {
	data, err := os.ReadFile(modelsPath())
	if err != nil {
		return nil
	}
	var models []modelRow
	if json.Unmarshal(data, &models) != nil {
		return nil
	}
	return models
}

func writeModels(models []modelRow) {
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		log.Fatal(err)
	}
	data, _ := json.Marshal(models)
	if err := os.WriteFile(modelsPath(), data, 0o644); err != nil {
		log.Fatal(err)
	}
}

func recordModel(name string) {
	for _, m := range readModels() {
		if m.Name == name {
			return
		}
	}
	writeModels(append(readModels(), modelRow{Name: name, Status: "present"}))
}

// flagValue returns the value after the given flag, or "".
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		log.Fatal("fake-strata: no subcommand")
	}
	switch args[0] {
	case "launch":
		for _, a := range args {
			if a == "--stop" {
				stop(args)
				return
			}
			if a == "--plan" {
				plan(args)
				return
			}
		}
		launch(args)
	case "serve":
		serve(args)
	case "host":
		host(args)
	case "models":
		listModels()
	case "install":
		install(args)
	default:
		log.Fatalf("fake-strata: unsupported invocation: %s", strings.Join(args, " "))
	}
}

// plan answers `launch --plan --output json`, the read-only call PAIR uses to
// learn which model this machine would run. A test names that model with
// FAKE_STRATA_PLAN_FAMILY and FAKE_STRATA_PLAN_MODEL; with neither set the fake
// refuses, as a CLI that cannot decide does, so a test that sets nothing drives
// PAIR's fallback to the model its manifest names.
func plan(args []string) {
	family, model := os.Getenv("FAKE_STRATA_PLAN_FAMILY"), os.Getenv("FAKE_STRATA_PLAN_MODEL")
	if family == "" || model == "" {
		fmt.Fprintln(os.Stderr, "fake-strata: cannot plan a launch: no model fits (set FAKE_STRATA_PLAN_*)")
		os.Exit(2)
	}
	out, err := json.Marshal(map[string]any{
		"schema_version": 1,
		"ok":             true,
		"plan": map[string]any{
			"profile": "launch-" + strings.ToLower(model),
			// The real plan carries the port, access kind and context it
			// would use; PAIR sets those itself, so a test that ever reads
			// them would be testing the wrong thing, and 8080 is what the
			// vendor's own default is.
			"settings": map[string]any{
				"schema": "strata.launch/1", "name": model, "family": family, "model": model,
				"context": 32768, "access": "local", "port": 8080,
			},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	if !slices.Contains(args, "--output") {
		fmt.Printf("Plan for '%s':\n  model %s %s\nNothing was changed.\n", model, family, model)
		return
	}
	fmt.Println(string(out))
}

// launch mirrors `strata launch ...`: it records the selected model,
// detaches a server for it, and returns without waiting.
func launch(args []string) {
	port := flagValue(args, "--port")
	family := flagValue(args, "--family")
	model := flagValue(args, "--model")
	if port == "" || family == "" || model == "" {
		log.Fatalf("fake-strata: launch needs --port --family --model, got: %s", strings.Join(args, " "))
	}
	name := strings.ToLower(family + "-" + model)
	recordModel(name)

	self, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	// The server must not inherit this launch command's stdout/stderr:
	// the manager reads those pipes to EOF, and a surviving grandchild
	// holding their write end open would hang it. Logs go to a file in
	// the state dir instead, which also leaves a breadcrumb when the
	// server fails to bind.
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		log.Fatal(err)
	}
	logFile, err := os.OpenFile(filepath.Join(stateDir(), "serve.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	child := exec.Command(self, "serve", "--port", port, "--name", name, "--preset", presetOf(args))
	detachChild(child)
	child.Stdin = nil
	child.Stdout = logFile
	child.Stderr = logFile
	if err := child.Start(); err != nil {
		log.Fatal(err)
	}
	_ = logFile.Close()
}

// serve is the detached HTTP server: /health for the readiness and health
// probes, /v1/models for loaded_models, /test-stop for `launch --stop`. With
// --keyed it mirrors an instance a person started through the GUI: /health
// answers, /v1/models refuses with the wording a missing or wrong key gets,
// and only the ready record tells what is loaded.
func serve(args []string) {
	port := flagValue(args, "--port")
	name := flagValue(args, "--name")
	if port == "" || name == "" {
		log.Fatal("fake-strata: serve needs --port and --name")
	}
	keyed := slices.Contains(args, "--keyed")
	preset := presetOf(args)
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		log.Fatal(err)
	}
	data, _ := json.Marshal(runningState{Port: mustAtoi(port), Name: name})
	if err := os.WriteFile(statePathFor(preset), data, 0o644); err != nil {
		log.Fatal(err)
	}
	// The ready record is what lets PAIR find this instance at all when the
	// fixed manifest port stays closed, and its pid is what ties the
	// instance to whoever launched it — PAIR only routes a GUI-launched
	// instance through the app host's gateway when that chain reaches.
	ready, _ := json.Marshal(map[string]any{
		"instance_id": preset, "pid": os.Getpid(),
		"bound_host": "127.0.0.1", "bound_port": mustAtoi(port),
		"model_id": name, "model_state": "ready", "api_state": "ready",
	})
	if err := os.WriteFile(readyPathFor(preset), ready, 0o644); err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"strata"}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		if keyed {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"missing or wrong API key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"` + name + `","object":"model"}]}`))
	})
	srv := &http.Server{Addr: "127.0.0.1:" + port, Handler: mux}
	mux.HandleFunc("/test-stop", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("stopping"))
		go func() {
			_ = os.Remove(statePathFor(preset))
			_ = srv.Close()
		}()
	})
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// host mirrors the Strata desktop app: it is the process a person double-
// clicks, its command line carries the script it runs (--script, the marker
// PAIR's manifest matches), it serves a keyless OpenAI surface on a port it
// picks and announces on stdout as `GATEWAY <port>`, and it launches the
// instance itself — a detached serve child, which it forwards requests to
// with the key the instance insists on. That forwarding is the whole point:
// inference that reaches the gateway works, while the keyed instance port
// refuses the same request. --key makes the gateway itself keyed, as a
// person who set a Serving-page key leaves it. The host never exits on its
// own; the tests kill it, exactly like quitting the app.
func host(args []string) {
	script := flagValue(args, "--script")
	servePort := flagValue(args, "--serve-port")
	family := flagValue(args, "--family")
	model := flagValue(args, "--model")
	if script == "" {
		log.Fatal("fake-strata: host needs --script")
	}
	if servePort != "" && (family == "" || model == "") {
		log.Fatalf("fake-strata: host with --serve-port needs --family --model, got: %s", strings.Join(args, " "))
	}
	key := flagValue(args, "--key")
	advertise := flagValue(args, "--advertise")
	if servePort == "" && advertise == "" {
		// An app with no instance still answers its gateway; a test that says
		// nothing about what it advertises left the fake guessing.
		log.Fatal("fake-strata: host without --serve-port needs --advertise")
	}
	name := strings.ToLower(family + "-" + model)
	if advertise == "" {
		advertise = name
	}

	gateway, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		// The real app host answers /health with 200 (its own page — the
		// broker's advertising gate checks only the status), so PAIR keeps
		// the app registered and the proxy backend healthy while routing
		// through the gateway.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"strata"}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("authorization") != "Bearer "+key {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"missing or wrong API key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"` + advertise + `","object":"model"}]}`))
	})
	srv := &http.Server{Handler: mux}

	// The instance the host launches is keyed like a real GUI instance: its
	// port refuses /v1/models, so only the ready record and the host's
	// gateway tell what it serves. It is a detached serve child, so the
	// parent chain from the instance reaches this host — the tie PAIR checks.
	// Without --serve-port the host is an idle app: gateway up, no instance.
	if servePort != "" {
		recordModel(name)
		self, err := os.Executable()
		if err != nil {
			log.Fatal(err)
		}
		if err := os.MkdirAll(stateDir(), 0o755); err != nil {
			log.Fatal(err)
		}
		logFile, err := os.OpenFile(filepath.Join(stateDir(), "serve.log"),
			os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			log.Fatal(err)
		}
		child := exec.Command(self, "serve", "--port", servePort, "--name", name,
			"--preset", presetOf(args), "--keyed")
		detachChild(child)
		child.Stdin = nil
		child.Stdout = logFile
		child.Stderr = logFile
		if err := child.Start(); err != nil {
			log.Fatal(err)
		}
		_ = logFile.Close()
	}

	go func() {
		if err := srv.Serve(gateway); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	fmt.Printf("GATEWAY %d\n", gateway.Addr().(*net.TCPAddr).Port)
	select {}
}

// stop mirrors `strata launch --stop [--preset NAME]`: with a preset it stops
// that one launch, without one it stops every launch the state files record.
// That distinction is what the manifest relies on: the Stop button owns the
// launch PAIR named and must leave a launch the person started themselves
// serving. A name with nothing running under it is a successful no-op, as it is
// for the real CLI.
func stop(args []string) {
	preset := flagValue(args, "--preset")
	targets := []string{statePathFor(preset)}
	if preset == "" {
		matches, err := filepath.Glob(statePathGlob())
		if err != nil {
			return
		}
		targets = matches
	}
	for _, path := range targets {
		stopOne(path)
	}
}

// stopOne asks the server recorded in path to shut down and waits for its port
// to close, so the manager's health poll sees a stopped engine promptly.
func stopOne(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return // nothing running under this name
	}
	var st runningState
	if json.Unmarshal(data, &st) == nil && st.Port != 0 {
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Post("http://127.0.0.1:"+strconv.Itoa(st.Port)+"/test-stop", "", nil)
		if err == nil {
			_ = resp.Body.Close()
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		client := &http.Client{Timeout: 500 * time.Millisecond}
		resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(st.Port) + "/health")
		if err != nil {
			break
		}
		_ = resp.Body.Close()
		time.Sleep(200 * time.Millisecond)
	}
	_ = os.Remove(path)
	// The ready record belongs to the launch too: leaving it behind would
	// let a stopped instance keep nominating its port to adoption.
	_ = os.Remove(strings.Replace(path, "running-", "ready-", 1))
}

func listModels() {
	models := readModels()
	var rows []map[string]any
	for _, m := range models {
		status := m.Status
		if status == "" {
			status = "present"
		}
		// The real CLI names the same model twice: "id" is what its launch and
		// install commands take, "name" is what it displays. PAIR's manifest
		// reads id, the desktop's own parser reads name.
		rows = append(rows, map[string]any{
			"id":               m.Name,
			"name":             m.Name,
			"component_status": status,
		})
	}
	out, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"ok":             true,
		"models":         rows,
	})
	fmt.Println(string(out))
}

func install(args []string) {
	family := flagValue(args, "--family")
	model := flagValue(args, "--model")
	if family == "" || model == "" {
		log.Fatalf("fake-strata: install needs --family --model, got: %s", strings.Join(args, " "))
	}
	recordModel(strings.ToLower(family + "-" + model))
}

func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
