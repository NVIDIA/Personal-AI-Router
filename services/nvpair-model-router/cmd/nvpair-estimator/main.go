// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"nvpair-latency-prediction/estimator"
	"nvpair-shared/applog"
)

func main() {
	ipcPath := flag.String("ipc", "", "IPC endpoint: Unix domain socket path or Windows named pipe (default: stdin/stdout)")
	showVersion := flag.Bool("version", false, "print version and exit")
	resolveLevel := applog.RegisterFlag(nil, slog.LevelInfo)
	flag.Parse()

	if *showVersion {
		fmt.Println(Version)
		os.Exit(0)
	}

	applog.Init("nvpair-estimator", resolveLevel())

	config, err := estimator.LoadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("estimator settings: %v", err)
	}
	var transport io.ReadWriteCloser
	if *ipcPath != "" {
		conn, err := dialIPC(*ipcPath)
		if err != nil {
			log.Fatalf("failed to connect to IPC endpoint %q: %v", *ipcPath, err)
		}
		transport = conn
		log.Printf("using IPC transport: %s", *ipcPath)
	} else {
		transport = newStdioTransport()
		log.Print("using stdio transport")
	}
	defer transport.Close()

	listener, err := net.Listen("tcp", config.ListenAddress)
	if err != nil {
		log.Fatalf("failed to listen on %s: %v", config.ListenAddress, err)
	}
	server, err := estimator.NewServer(config, nil)
	if err != nil {
		log.Fatalf("failed to start the estimator: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-sigCh:
			log.Printf("received %s, shutting down", sig)
			cancel()
		case <-ctx.Done():
		}
	}()

	go server.KeepWarm(ctx)
	go serveHTTP(ctx, listener, server)

	codec := NewCodec(transport)
	mgr := newManager(codec, server)

	if err := mgr.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatalf("manager error: %v", err)
	}
	log.Print("shutdown complete")
}

// serveHTTP answers the proxies' scoring requests until ctx ends.
func serveHTTP(ctx context.Context, listener net.Listener, server *estimator.Server) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := http.Serve(listener, server.Handler()); err != nil && ctx.Err() == nil {
			slog.Error("scoring endpoint stopped", "error", err)
		}
	}()
	<-ctx.Done()
	listener.Close()
	<-done
}
