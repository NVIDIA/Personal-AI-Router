<!--
SPDX-FileCopyrightText: Copyright (c) 2026 Forgekeeper Studios
SPDX-License-Identifier: Apache-2.0
-->

# MemryX MX3 external adapter (experimental)

This contribution adds a **typed native tensor** facade to PAIR for independent
vision inference jobs on a MemryX MX3. PAIR remains the request router; an
operator-provisioned native service owns the accelerator, compiled DFPs and
physical execution. It does not expose MX3 as a chat or embedding model, combine
GPU memory, or imply that a model can be sharded across nodes.

## Backend contract

The reference local adapter uses Python's standard library and binds to
(127.0.0.1) only. The operator supplies the address and paths of an existing
compatible native service. A PAIR node discovers only explicitly ready model
identities. The facade supports:

- `GET /health`: current hardware/admission status, completed-job counter and
  capability count.
- `GET /v1/models`: typed, ready MX3 models and supported input shapes.
- `POST /v1/mx3/infer`: a model ID and numeric tensor, with a native completion
  receipt or an explicit failure. No silent CPU fallback or chat endpoint.

The existing engine-manager external-listener adoption path is used; PAIR does
not bundle or install a vendor manager, driver, DFP, model weights or an
accelerator-service package, and it does not own the external process. The
operator must configure and launch the backend **before** enabling it. The
private native service used during development is not a dependency shipped by
this PR.

## Local validation

In an isolated test environment, launch the reference adapter using an
operator-provided compatible registry or Nexus service. The command-line
`--help` lists the actual backend-specific options.

```sh
python -B memryx_adapter.py --backend registry --upstream-base http://127.0.0.1:<native-service-port> --registry-prefix <registry-prefix> --port 19001
```

For a Nexus-compatible backend, supply its explicit DFP input contracts using `--nexus-contracts` or equivalent catalog metadata. A metrics-only video service is not sufficient for native tensor output; the adapter requires verifiable outputs and closure. The shared registry backend is the hardware-tested route.

After building the modified Go proxy, use the standalone verification helper
with an operator-owned JSON tensor. An actual compiled DFP and input layout must
already be admitted by the native service.

```sh
python -B verify_proxy.py --help
python -B verify_proxy.py --proxy-base http://127.0.0.1:19000 --model mx3:Handpose_estimation_mediapipe_224_224_3_onnx --tensor-file <operator-owned-tensor.json>
```

Alternatively, the helper can start its own isolated proxy process with
`--proxy-executable`; it registers only the local test node and stops only its
own process. It emits a sanitized validation summary, not raw tensors, machine
names or internal service identifiers.

## Evidence and limitations

An initial on-metal Windows test exercised a freshly built PAIR proxy, an
explicit local adapter and existing native PCIe MX3 service using a real
operator-cropped hand ROI. It returned 21 landmarks, four output ports and 128
finite values. The native completed-job counter advanced 21 to 22, with no CPU
inference fallback; reported output digests were independently matched against
the native receipt readback. Native elapsed time was 4025.41 ms; adapter wall
time was 4172 ms. This was a local single-node routing proof before subsequent
hardening, not an end-to-end peer discovery, TLS, production workload
integration, accuracy or speedup benchmark. The PAIR lifecycle events follow
existing response-commit semantics; they are not physical accelerator start
timestamps. Use the native receipt for inference duration.

Host status, model availability and partial errors are distinct from successful
physical execution. The source tests exercise route, admission, external
adoption and failure behavior; hardware evidence remains a separate test.
After hardening, a fresh native registry generation on the same Windows device
completed a direct qualification and then the final isolated PAIR proxy request.
The completion counter advanced 1 to 2, native latency was 1114.75 ms for the
PAIR-routed request, and all four output digests matched the earlier known
output. It returned 21 landmarks and 128 finite values with no fallback. The
isolated proxy emitted the expected typed lifecycle events and its listeners
were released, but the child process returned exit code 1 on shutdown. The
helper reports delivery and teardown outcomes separately rather than calling
that a clean end-to-end teardown.

The typed request is dispatched once after owner selection; it is not silently
replayed after a timeout, HTTP 5xx, or uncertain transport loss. Request IDs are
not an exactly-once/idempotency protocol. The usual PAIR retry policy for other
engines is unchanged.

A second Windows host with matching SDK/driver binaries failed both the official
shared and local mode single-frame benchmarks after verified manager recovery.
It remains unqualified for this accelerator route. This contribution does not
claim two-host scheduling, peer discovery or cluster TLS hardware validation.
