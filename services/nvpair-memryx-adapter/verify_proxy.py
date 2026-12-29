# SPDX-FileCopyrightText: Copyright (c) 2026 Forgekeeper Studios.
# SPDX-License-Identifier: Apache-2.0

"""Exercise an operator-provisioned isolated PAIR MX3 proxy using a local JSON tensor.

No model, input, proof receipt or host-specific paths are bundled.
The summary intentionally omits raw tensors, file paths, receipt IDs and worker PIDs.
This verifies an API contract, not independent hardware attestation or model accuracy.
"""
from __future__ import annotations

import argparse
import json, os, queue, socket, subprocess, tempfile, threading, uuid
from pathlib import Path
import sys
import time

from memryx_adapter import (
    BY_ID, MAX_BODY, Failure, clean_hand_roi, clean_outputs, digest,
    finite_number, flatten, integer, json_url, safe_base,
)


def run(base: str, model: str, raw_tensor: object) -> dict:
    base=safe_base(base)
    c=BY_ID.get(model)
    if c is None:
        raise Failure(422,"Unknown typed MX3 model")
    values=flatten(raw_tensor,c.shape,c.encoding)
    health=json_url(base,"/health")
    if (health.get("engine")!="memryx" or health.get("hardware_ready") is not True
            or health.get("cpu_fallback_allowed") is not False or health.get("busy") is True):
        raise Failure(503,"Isolated MX3 proxy is not ready")
    catalog=json_url(base,"/v1/models")
    rows=catalog.get("data")
    if not isinstance(rows,list):
        raise Failure(502,"Invalid proxy catalog")
    matching=[row for row in rows if isinstance(row,dict) and row.get("id")==model]
    if (len(matching)!=1 or matching[0].get("hardware_ready") is not True
            or matching[0].get("task")!=c.task or matching[0].get("input_shape")!=list(c.shape)
            or matching[0].get("encoding")!=c.encoding):
        raise Failure(503,"Requested typed model not in ready catalog")
    start=time.monotonic()
    result=json_url(base,"/v1/mx3/infer",{"model":model,"input":values},timeout=60)
    elapsed=(time.monotonic()-start)*1000
    if (result.get("model")!=model or result.get("task")!=c.task
            or result.get("hardware_authority")!="native_mx3_pcie"
            or result.get("cpu_fallback_used") is not False):
        raise Failure(502,"Proxy result authority or capability mismatch")
    summary={"model":model,"task":c.task,"reported_hardware_authority":"native_mx3_pcie",
             "reported_cpu_fallback_used":False,"wall_ms":round(elapsed,3),
             "raw_input_or_output_included":False,"model_accuracy_validated":False}
    if "outputs" in result:
        outputs=clean_outputs(result["outputs"],c.task)
        before=result.get("completed_requests_before")
        after=result.get("completed_requests_after")
        latency=result.get("native_latency_ms")
        if (not integer(before) or not integer(after) or after<=before or not finite_number(latency)
                or latency<0 or result.get("output_count")!=sum(o["elements"] for o in outputs)
                or (len(outputs)==1 and result.get("output_sha256")!=outputs[0]["sha256"])
                or (len(outputs)>1 and result.get("output_sha256") is not None)):
            raise Failure(502,"Native registry result summary mismatch")
        summary.update(backend_contract="registry",native_latency_ms=latency,
                       reported_completed_counter_advanced=True,
                       output_port_elements=[o["elements"] for o in outputs],
                       output_count=sum(o["elements"] for o in outputs),
                       reported_digest_format_valid=True,
                       full_tensor_hash_recomputed=False)
        if c.task=="hand_landmarks":
            hand=clean_hand_roi(result.get("hand_roi"))
            summary.update(hand_consumer_ready=result.get("consumer_ready") is True,
                           hand_present=hand["hand_present"],
                           landmark_count=len(hand["landmarks_normalized_roi"]))
    else:
        frames=result.get("frames")
        if result.get("frames_completed")!=1 or not isinstance(frames,list) or len(frames)!=1:
            raise Failure(502,"Nexus frame result incomplete")
        frame=frames[0]
        if not isinstance(frame,dict) or not digest(frame.get("output_sha256")):
            raise Failure(502,"Nexus output digest missing")
        summary.update(backend_contract="nexus",reported_frames_completed=1,
                       reported_digest_format_valid=True,
                       full_tensor_hash_recomputed=False)
    return summary


class ProxyIPC:
    """Bounded, local test registration; not live discovery or trust."""
    def __init__(self,process):
        self.process=process
        self.seq=0
        self.messages=[]
        self.queue=queue.Queue(maxsize=1024)
        threading.Thread(target=self._read,daemon=True).start()

    def _read(self):
        for line in self.process.stdout:
            try:
                msg=json.loads(line)
                if isinstance(msg,dict):self.queue.put(msg,timeout=1)
            except (ValueError,queue.Full):
                continue

    def receive(self,deadline):
        try:return self.queue.get(timeout=max(0.001,deadline-time.monotonic()))
        except queue.Empty:raise Failure(504,"Isolated proxy IPC response timed out") from None

    def call(self,method,params=None,wait=True):
        self.seq+=1
        ident=self.seq
        msg={"jsonrpc":"2.0","method":method}
        if params is not None:msg["params"]=params
        if wait:msg["id"]=ident
        self.process.stdin.write(json.dumps(msg,separators=(",",":"))+"\n")
        self.process.stdin.flush()
        if not wait:return None
        deadline=time.monotonic()+12
        while True:
            result=self.receive(deadline)
            if result.get("id")==ident:
                if "error" in result:raise Failure(502,"Isolated proxy IPC refused")
                return result.get("result")
            self.messages.append(result)
            if time.monotonic()>deadline:raise Failure(504,"Isolated proxy IPC response timed out")

    def verify_workload(self,model,node):
        deadline=time.monotonic()+8
        methods=("workload:submitted","workload:started","workload:completed","workload:errored")
        while True:
            rows=[(m["method"],m["params"]["workloadInfo"]) for m in self.messages
                  if m.get("method") in methods and m.get("params",{}).get("workloadInfo",{}).get("model")==model]
            terminal=[(method,row) for method,row in rows if method in methods[2:]]
            if terminal:break
            self.messages.append(self.receive(deadline))
            if time.monotonic()>deadline:raise Failure(504,"Isolated workload event deadline")
        ids={row.get("id") for _,row in rows}
        if (len(terminal)!=1 or terminal[0][0]!="workload:completed"
                or terminal[0][1].get("scheduledOn")!=node or len(ids)!=1 or None in ids
                or not all(row.get("engine")=="memryx" and row.get("kind")=="native-tensor" for _,row in rows)
                or not all(any(event==method for event,_ in rows) for method in methods[:3])):
            raise Failure(502,"Typed workload lifecycle proof failed")


def port_free(port):
    with socket.socket() as sock:
        sock.settimeout(2)
        return sock.connect_ex(("127.0.0.1",port))!=0


def run_isolated(executable,backend_port,facade_port,model,tensor):
    """Start one supplied proxy only; use throwaway state and local IPC registration."""
    if not (1<=backend_port<=65535 and 1<=facade_port<=65535 and backend_port!=facade_port):
        raise Failure(422,"Invalid distinct loopback ports")
    executable=executable.resolve(strict=True)
    if not executable.is_file() or not port_free(facade_port):
        raise Failure(409,"Proxy executable absent or isolated facade port occupied")
    backend=f"http://127.0.0.1:{backend_port}"
    health=json_url(backend,"/health")
    if (health.get("engine")!="memryx" or health.get("hardware_ready") is not True
            or health.get("cpu_fallback_allowed") is not False or health.get("busy") is True):
        raise Failure(503,"External MX3 adapter is not ready")
    models=json_url(backend,"/v1/models").get("data",[])
    ready_ids=[r["id"] for r in models if isinstance(r,dict) and r.get("hardware_ready") is True
               and isinstance(r.get("id"),str) and r["id"] in BY_ID]
    if model not in ready_ids:raise Failure(503,"Requested DFP is not ready")
    node="isolated-mx3-proof-"+uuid.uuid4().hex
    with tempfile.TemporaryDirectory(prefix="pair-mx3-proof-") as state:
        env=dict(os.environ,LOCALAPPDATA=state,XDG_CONFIG_HOME=state)
        # The child owns only this isolated proof. No existing process is stopped.
        child=subprocess.Popen([str(executable),"--log-level","warn"],cwd=str(executable.parent),
             env=env,stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,
             text=True,encoding="utf-8",creationflags=getattr(subprocess,"CREATE_NO_WINDOW",0))
        ipc=ProxyIPC(child)
        try:
            enabled=ipc.call("facade/enable",{"engine":"memryx","port":facade_port,"ignorePersistedPort":True})
            if enabled!={"engine":"memryx","port":facade_port}:
                raise Failure(502,"Isolated facade bound an unexpected port")
            accepted=ipc.call("memryx:node/set-local-backend",{"engine":"memryx","host":"127.0.0.1",
                              "port":backend_port,"healthy":True})
            if accepted!={"ok":True}:raise Failure(502,"Isolated local backend rejected")
            ipc.call("memryx:discovery:nodes",{"nodes":[{
                "discoveryRecordId":node,"identityVerification":"local","hostUuid":node,
                "name":"isolated-mx3-proof","ip":"127.0.0.1","trusted":True,
                "services":{"mx":{"port":facade_port}},"modelsByEngine":{"memryx":ready_ids},
                "lastSeen":int(time.time())}]},wait=False)
            nodes=ipc.call("memryx:nodes/list").get("nodes",[])
            if not any(n.get("id")==node and model in n.get("models",[]) for n in nodes):
                raise Failure(502,"Explicit local model registration not observed")
            summary=run(f"http://127.0.0.1:{facade_port}",model,tensor)
            ipc.verify_workload(model,node)
            summary.update(isolated_proxy_process=True,typed_workload_lifecycle_observed=True,
                           cluster_discovery_or_remote_trust_proven=False,
                           workload_started_timestamp_is_hardware_start=False)
        finally:
            if child.poll() is None:
                try:ipc.call("shutdown")
                except (Failure,OSError):pass
                try:child.wait(timeout=6)
                except subprocess.TimeoutExpired:
                    child.terminate()
                    try:child.wait(timeout=6)
                    except subprocess.TimeoutExpired:
                        child.kill();child.wait(timeout=6)
            if child.stdin:child.stdin.close()
            if child.stdout:child.stdout.close()
    return report_teardown(summary,child.returncode,port_free(facade_port))


def report_teardown(summary,returncode,listener_released):
    # A delivered inference remains evidence even when isolated teardown is
    # imperfect. Preserve its summary and report the distinction explicitly;
    # the CLI still returns nonzero for a failed full-proof teardown.
    clean=returncode==0 and listener_released is True
    return {**summary,"proxy_exit_code":returncode,
            "isolated_listener_released":listener_released,"teardown_clean":clean,
            "full_proof_success":clean}

def main():
    parser=argparse.ArgumentParser(description=__doc__)
    proxy=parser.add_mutually_exclusive_group(required=True)
    proxy.add_argument("--proxy-base",help="Operator-supplied already-running isolated loopback PAIR proxy origin")
    proxy.add_argument("--proxy-executable",type=Path,help="Operator-supplied standalone PAIR proxy executable to start in isolated state")
    parser.add_argument("--backend-port",type=int,default=19001)
    parser.add_argument("--facade-port",type=int,default=19000)
    parser.add_argument("--model",required=True,choices=tuple(BY_ID))
    parser.add_argument("--tensor-file",required=True,type=Path,help="Operator-supplied JSON numeric tensor; no input is bundled")
    args=parser.parse_args()
    try:
        # Read only; never print or copy the input path or tensor.
        with args.tensor_file.open("rb") as f:
            data=f.read(MAX_BODY+1)
        if len(data)>MAX_BODY:raise Failure(413,"Tensor file exceeds request limit")
        tensor=json.loads(data)
        summary=(run(args.proxy_base,args.model,tensor) if args.proxy_base else
                 run_isolated(args.proxy_executable,args.backend_port,args.facade_port,args.model,tensor))
        print(json.dumps(summary,indent=2,allow_nan=False))
    except (Failure,ValueError,TypeError,OSError,OverflowError,subprocess.SubprocessError):
        print("MX3 proxy contract verification failed; no raw input or output was printed.",file=sys.stderr)
        return 1
    return 1 if summary.get("full_proof_success") is False else 0


if __name__=="__main__":
    raise SystemExit(main())