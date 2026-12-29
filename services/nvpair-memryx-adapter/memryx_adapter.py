# SPDX-FileCopyrightText: Copyright (c) 2026 Forgekeeper Studios.
# SPDX-License-Identifier: Apache-2.0

"""Local MemryX backend for a typed PAIR engine. No chat-model impersonation.
The vendor-specific upstream URL+paths are explicit operator parameters.
All upstream requests remain loopback; PAIR owns cluster transport and trust.
"""
from __future__ import annotations
import argparse, json, math, re, threading, time, urllib.request, urllib.error
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit
from dataclasses import dataclass
from typing import Any
from pathlib import Path

MAX_BODY=32*1024*1024
SHA=re.compile(r"^[0-9a-fA-F]{64}$")
@dataclass(frozen=True)
class Capability:
    name:str
    registry_key:str
    task:str
    shape:tuple[int,...]
    registry_capability:str
    encoding:str
    nexus_video:bool=True

CAPS=(
    Capability("Handpose_estimation_mediapipe_224_224_3_onnx","dfp-42df5f93f980","hand_landmarks",(224,224,3),"mx3.hand_landmarks_roi","rgb8"),
    Capability("Face_landk_160_160_3_onnx","face","face_landmarks",(160,160,3),"mx3.face_landmarks","rgb8"),
    Capability("mobilenet_v1","A","image_classification",(224,224,3),"mx3.image_classification","float32",False),
    Capability("Super_Resolution_224_224_1_onnx","B","image_super_resolution",(224,224,1),"mx3.image_super_resolution","float32",False),
)
BY_ID={"mx3:"+c.name:c for c in CAPS}
def name_match(row,c):
    return isinstance(row,dict) and row.get("native_key")==c.registry_key and row.get("name")==c.name
def digest(x):return isinstance(x,str) and bool(SHA.fullmatch(x))
def integer(x):return type(x) is int
def finite_number(x):
    try:return type(x) in (int,float) and math.isfinite(x)
    except OverflowError:return False

def exact_input_shape(row,c):
    ports=row.get("ports")
    inputs=ports.get("inport_info") if isinstance(ports,dict) else None
    return (isinstance(inputs,list) and len(inputs)==1 and isinstance(inputs[0],dict)
            and inputs[0].get("mxa_shape")==[c.shape[0],c.shape[1],1,c.shape[2]]
            and inputs[0].get("raw_dtype")=="float32")

OUTPUT_ELEMENTS={
    "hand_landmarks":(1,1,63,63),
    "face_landmarks":(143,),
    "image_classification":(1000,),
    "image_super_resolution":(451584,),
}

def clean_outputs(raw,task):
    counts=OUTPUT_ELEMENTS[task]
    if not isinstance(raw,list) or len(raw)!=len(counts):
        raise Failure(502,"Native output port count mismatch")
    out=[]
    for index,(row,count) in enumerate(zip(raw,counts)):
        if not (isinstance(row,dict) and integer(row.get("port")) and row["port"]==index
                and integer(row.get("elements")) and row["elements"]==count
                and row.get("finite") is True and digest(row.get("sha256"))):
            raise Failure(502,"Native output receipt incomplete")
        sample=row.get("sample")
        if not isinstance(sample,list) or len(sample)!=min(8,count) or not all(finite_number(v) for v in sample):
            raise Failure(502,"Native output sample invalid")
        # Expose only the public typed shape. Upstream extra keys may contain paths.
        out.append({"port":index,"elements":count,"sha256":row["sha256"].lower(),
                    "sample":sample,"finite":True})
    return out

def clean_hand_roi(raw):
    if not isinstance(raw,dict):raise Failure(502,"Native hand consumer result missing")
    present=raw.get("hand_present")
    score=raw.get("presence_raw_logit")
    handed_score=raw.get("handedness_raw_logit")
    points=raw.get("landmarks_normalized_roi")
    world=raw.get("world_landmarks_raw")
    def triplets(value,count):
        return isinstance(value,list) and len(value)==count and all(
            isinstance(v,list) and len(v)==3 and all(finite_number(x) for x in v) for v in value)
    if not (type(present) is bool and finite_number(score) and present==(score>0)
            and raw.get("presence_threshold_raw_logit")==0 and raw.get("probability_computed") is False
            and finite_number(handed_score) and raw.get("handedness")==("Right" if handed_score>0 else "Left")
            and triplets(points,21 if present else 0) and triplets(world,21)
            and raw.get("world_projection_admitted") is False and raw.get("full_frame_tracking_admitted") is False
            and raw.get("cpu_neural_inference") is False):
        raise Failure(502,"Native hand consumer result invalid")
    return {"hand_present":present,"presence_raw_logit":score,"presence_threshold_raw_logit":0.0,
            "probability_computed":False,"handedness_raw_logit":handed_score,
            "handedness":raw["handedness"],"landmarks_normalized_roi":points,"world_landmarks_raw":world,
            "world_projection_admitted":False,"full_frame_tracking_admitted":False,
            "consumer_scope":"operator-cropped, aligned hand ROI only","cpu_neural_inference":False}
class Failure(Exception):
    def __init__(self,status,message):self.status=status;super().__init__(message)
class RejectRedirect(urllib.request.HTTPRedirectHandler):
    """An MX3 upstream must never redirect private tensors beyond its configured origin."""
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

# Do not inherit HTTP(S)_PROXY, Windows Internet Settings, or an ambient
# process-wide opener. PAIR owns the only network transport boundary.
LOCAL_HTTP_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), RejectRedirect())

def json_url(base,path,body=None,timeout=15):
    base=safe_base(base)
    if (not isinstance(path,str) or not path.startswith("/") or path.startswith("//")
            or any(ord(ch)<32 or ord(ch)==127 for ch in path) or "\\" in path or "#" in path):
        raise ValueError("Invalid configured upstream path")
    req=urllib.request.Request(base+path,data=None if body is None else json.dumps(body,separators=(",",":")).encode(),headers={"Content-Type":"application/json"})
    try:
        with LOCAL_HTTP_OPENER.open(req,timeout=timeout) as r:
            data=r.read(MAX_BODY+1)
            if len(data)>MAX_BODY:raise Failure(502,"Upstream response exceeded limit")
            value=json.loads(data)
            if not isinstance(value,dict):raise Failure(502,"Native upstream returned invalid JSON object")
            return value
    except urllib.error.HTTPError as e:
        # Raw vendor responses may carry local file paths; never relay them over PAIR.
        raise Failure(409 if e.code==409 else 503,"Native upstream rejected or timed out") from None
    except (OSError,ValueError):raise Failure(503,"Native upstream unavailable") from None
def flatten(tensor,shape,encoding):
    if not isinstance(tensor,list):raise Failure(422,"input must be a numeric tensor")
    count=math.prod(shape)
    def walk(x,dims):
        if not dims:
            if isinstance(x,bool) or not isinstance(x,(int,float)) or not math.isfinite(x):raise Failure(422,"input has a non-finite or nonnumeric value")
            if encoding=="rgb8" and not (0<=x<=255 and int(x)==x):raise Failure(422,"RGB inputs must be integer 0..255")
            return [x]
        if not isinstance(x,list) or len(x)!=dims[0]:raise Failure(422,"input tensor shape mismatch")
        return [z for a in x for z in walk(a,dims[1:])]
    if len(tensor)==count and all(not isinstance(v,list) for v in tensor):
        return [walk(x,())[0] for x in tensor]
    return walk(tensor,shape)
def safe_base(value):
    # Literal loopback only; normalize localhost rather than invoking DNS.
    if not isinstance(value,str) or not re.fullmatch(r"http://(?:127\.0\.0\.1|localhost|\[::1\])(?::[0-9]{1,5})?/?",value,re.IGNORECASE):
        raise ValueError("Explicit loopback HTTP origin required")
    u=urlsplit(value)
    if u.port is not None and not 1<=u.port<=65535:
        raise ValueError("Invalid loopback service port")
    host="[::1]" if u.hostname=="::1" else "127.0.0.1"
    return "http://"+host+(f":{u.port}" if u.port is not None else "")
class RegistryBackend:
    def __init__(self,base,prefix): self.base=safe_base(base);self.prefix=prefix.rstrip("/")
    def get(self,p):return json_url(self.base,self.prefix+p)
    def post(self,p,body):return json_url(self.base,self.prefix+p,body,timeout=45)
    def inventory(self,allow_busy=False):
        s=self.get("/status");n=s.get("native",{})
        if not isinstance(n,dict):raise Failure(502,"Native registry status invalid")
        age=s.get("snapshot_age_s")
        pid=s.get("worker_pid")
        busy=n.get("request_active")
        completed=n.get("completed_requests")
        models=s.get("models")
        verified=(s.get("schema")=="starframe.mx3.native-registry.v1" and s.get("stale") is False
            and finite_number(age) and 0<=age<=5 and integer(pid) and pid>0 and pid==n.get("worker_pid")
            and n.get("provider")=="mx3" and n.get("mode")=="SHARED"
            and integer(n.get("device_id")) and n["device_id"]==0 and integer(n.get("chip_count")) and n["chip_count"]>0
            and n.get("fallback_used") is False and s.get("cpu_neural_fallback") is False
            and n.get("registration_errors")==[] and type(busy) is bool and (allow_busy or not busy)
            and integer(completed) and completed>=0 and isinstance(models,list))
        rows={}
        if verified:
            for c in CAPS:
                matching=[r for r in models if name_match(r,c)]
                m=matching[0] if len(matching)==1 else None
                if m and exact_input_shape(m,c) and digest(m.get("sha256")) and m.get("worker_pid")==pid and m.get("present") is True and m.get("registration_eligible") is True and m.get("registered_ready") is True and m.get("synthetic_compile_only") is False:
                    # A typed consumer must be explicitly ready; raw classification/super-res are not chat or semantics.
                    if c.encoding!="rgb8" or m.get("consumer_ready") is True:rows[c.name]=m
        return {"verified":bool(verified),"worker_pid":pid,"completed":completed if integer(completed) else 0,"rows":rows,"device_id":n.get("device_id"),"busy":busy is True}
    def infer(self,c,values):
        i=self.inventory();m=i["rows"].get(c.name)
        if not i["verified"] or not m or i["completed"]<=0:raise Failure(503,"MX3 registry is not currently hardware-qualified and ready")
        # Real registry has stable capability-specific preprocessing, not an implicit model/path selection.
        r=self.post("/jobs",{"capability_id":c.registry_capability,"inputs":{"tensor":values}}).get("job",{})
        if not isinstance(r,dict):raise Failure(502,"Native job receipt invalid")
        jid=r.get("job_id")
        if not isinstance(jid,str) or not re.fullmatch(r"mx3-[0-9a-f]{32}",jid):raise Failure(502,"Native receipt identity missing")
        other=self.get("/receipts/"+jid).get("receipt",{})
        if not isinstance(other,dict):raise Failure(502,"Native receipt readback invalid")
        outputs=clean_outputs(r.get("outputs"),c.task)
        checks=("job_id","receipt_id","capability_id","state","provider","execution","mode","worker_pid","device_id","dfp_sha256","output_count","outputs","output_sha256","fallback_used","latency_ms","consumer_ready","semantic_accuracy_claimed")
        latency=r.get("latency_ms")
        consumer_ready=r.get("consumer_ready")
        if not(r.get("state")=="completed" and r.get("capability_id")==c.registry_capability
                and r.get("provider")=="mx3" and r.get("execution")=="mx3-hardware" and r.get("mode")=="SHARED"
                and r.get("receipt_id")==jid and r.get("fallback_used") is False
                and r.get("worker_pid")==i["worker_pid"] and r.get("device_id")==i["device_id"]
                and digest(r.get("dfp_sha256")) and r["dfp_sha256"].lower()==m["sha256"].lower()
                and integer(r.get("output_count")) and r["output_count"]==sum(o["elements"] for o in outputs)
                and ((len(outputs)==1 and digest(r.get("output_sha256")) and r["output_sha256"].lower()==outputs[0]["sha256"])
                    or (len(outputs)>1 and r.get("output_sha256") is None))
                and finite_number(latency) and latency>=0 and type(consumer_ready) is bool
                and r.get("semantic_accuracy_claimed") is False and all(other.get(k)==r.get(k) for k in checks)):
            raise Failure(502,"Native receipt failed ownership or readback validation")
        hand=None
        if c.task=="hand_landmarks":
            if consumer_ready is not True or other.get("hand_roi")!=r.get("hand_roi"):
                raise Failure(502,"Native hand consumer receipt readback mismatch")
            hand=clean_hand_roi(r.get("hand_roi"))
        after=self.inventory(allow_busy=True)
        after_model=after["rows"].get(c.name)
        if (not after["verified"] or after["worker_pid"]!=i["worker_pid"]
                or after["completed"]<=i["completed"] or not after_model
                or after_model["sha256"].lower()!=m["sha256"].lower()):
            raise Failure(502,"Native execution counter or model owner changed")
        return {"model":"mx3:"+c.name,"task":c.task,"hardware_authority":"native_mx3_pcie","cpu_fallback_used":False,"receipt_id":r["receipt_id"],"job_id":jid,"worker_pid":r["worker_pid"],"device_id":r["device_id"],"dfp_sha256":r["dfp_sha256"].lower(),"output_sha256":outputs[0]["sha256"] if len(outputs)==1 else None,"outputs":outputs,"output_count":r["output_count"],"native_latency_ms":latency,"completed_requests_before":i["completed"],"completed_requests_after":after["completed"],"hash_scope":"reported native tensor digests matched against distinct receipt readback, not recomputed full tensors","hand_roi":hand,"consumer_ready":consumer_ready}
def manifest_path(value):
    if not isinstance(value,str) or not value or "\x00" in value:return None
    return value.replace("\\","/").casefold()

def nexus_input_contract(row,c,entries):
    # Existing Nexus catalogs may omit layout. Only an explicitly declared
    # matching contract (catalog metadata or operator-supplied manifest) counts.
    contracts=[]
    if isinstance(row.get("input_contract"),dict):contracts.append(row["input_contract"])
    provenance=row.get("provenance")
    extra=provenance.get("extra") if isinstance(provenance,dict) else None
    if isinstance(extra,dict) and isinstance(extra.get("input_contract"),dict):
        contracts.append(extra["input_contract"])
    paths={p for p in (manifest_path(row.get("path")),manifest_path(row.get("relative_path"))) if p}
    matches=[entry for entry in entries if isinstance(entry,dict) and manifest_path(entry.get("path")) in paths]
    if len(matches)>1:raise Failure(422,"DFP input contract is ambiguous")
    if matches:
        if not isinstance(matches[0].get("input_contract"),dict):raise Failure(422,"DFP input contract missing")
        contracts.append(matches[0]["input_contract"])
    if not contracts:raise Failure(422,"No explicit matching Nexus DFP input contract")
    canonical=[]
    h,w,ch=c.shape
    for contract in contracts:
        layout=contract.get("layout")
        shape=contract.get("shape")
        dtype=contract.get("dtype")
        expect=[1,ch,h,w] if layout=="NCHW" else [1,h,w,ch] if layout=="NHWC" else None
        if (expect is None or not isinstance(shape,list) or not all(integer(v) for v in shape)
                or shape!=expect or dtype not in ("float32","tensor(float)","float")):
            raise Failure(422,"Nexus DFP layout/shape/dtype contract mismatch")
        canonical.append(layout)
    if len(set(canonical))!=1:raise Failure(422,"Conflicting Nexus DFP layout metadata")
    return canonical[0]

def nexus_tensor(c,values,layout):
    h,w,ch=c.shape
    if len(values)!=h*w*ch:raise Failure(422,"Nexus RGB extent mismatch")
    normalized=[((x-127)*0.0078740157 if c.task=="face_landmarks" else x/255.0) for x in values]
    if layout=="NCHW":
        return [[[[normalized[(y*w+x)*ch+k] for x in range(w)] for y in range(h)] for k in range(ch)]]
    if layout=="NHWC":
        return [[[normalized[(y*w+x)*ch:(y*w+x+1)*ch] for x in range(w)] for y in range(h)]]
    raise Failure(422,"Unsupported Nexus DFP layout")

def bounded_tensor_count(value,budget,depth=0):
    if depth>8:raise Failure(502,"Native tensor nesting exceeds limit")
    if finite_number(value):return 1
    if not isinstance(value,list) or not value:raise Failure(502,"Native output is not finite numeric tensor data")
    count=0
    for child in value:
        count+=bounded_tensor_count(child,budget-count,depth+1)
        if count>budget:raise Failure(502,"Native output tensor exceeds declared extent")
    return count

class NexusBackend:
    """Optional existing video/CV backend, not the language-model router."""
    def __init__(self,base,status_path,catalog_path,video_path,contract_entries=()):
        self.base=safe_base(base);self.status_path=status_path;self.catalog_path=catalog_path;self.video_path=video_path
        self.contract_entries=contract_entries
    def inventory(self,allow_busy=False):
        s=json_url(self.base,self.status_path);n=s.get("native_execution",{});v=s.get("video_stream",{});owner=s.get("manager_monitor",{})
        if not all(isinstance(x,dict) for x in (n,v,owner)):raise Failure(502,"Nexus status is invalid")
        completed=n.get("completed_frames",0)
        busy=bool(n.get("active_contexts") or v.get("active") or s.get("loaded_dfp"))
        verified=(s.get("physical_device_verified") is True and s.get("snapshot_stale") is False
                  and owner.get("owner_verified") is True and (allow_busy or not busy)
                  and integer(completed) and completed>=0)
        rows={}
        if verified and completed>0 and n.get("hardware_execution_confirmed") is True:
            entries=json_url(self.base,self.catalog_path).get("entries")
            if not isinstance(entries,list):raise Failure(502,"Nexus catalog is invalid")
            for c in CAPS:
                if not c.nexus_video:continue
                matching=[e for e in entries if isinstance(e,dict) and e.get("name")==c.name and
                          isinstance(e.get("path"),str) and e.get("runtime_compatible") is True]
                if len(matching)!=1:continue
                e=matching[0]
                try:layout=nexus_input_contract(e,c,self.contract_entries)
                except Failure:continue
                rows[c.name]={**e,"validated_layout":layout}
        return {"verified":bool(verified),"worker_pid":None,"completed":completed if integer(completed) else 0,
                "rows":rows,"device_id":0,"busy":busy}
    def infer(self,c,values):
        i=self.inventory();row=i["rows"].get(c.name)
        if not i["verified"] or not row:raise Failure(503,"Nexus MX3 lacks explicit DFP contract, successful native execution, or is busy")
        tensor=nexus_tensor(c,values,row["validated_layout"])
        import uuid
        stream="pair-mx3-"+uuid.uuid4().hex
        result=None
        try:
            r=json_url(self.base,self.video_path,{"stream_id":stream,"dfp_path":row["path"],"frames":[{"input":tensor}],"device_ids":[0],"infer_timeout_s":12},timeout=30)
            m=r.get("metrics",{})
            if (not isinstance(m,dict) or r.get("ok") is not True or r.get("stream_id")!=stream
                    or manifest_path(r.get("dfp_path"))!=manifest_path(row["path"])
                    or r.get("provider")!="mx3-native-hardware" or r.get("hardware_authority")!="native_mx3_pcie"
                    or r.get("cpu_fallback_used") is not False or m.get("native_execution_confirmed") is not True
                    or m.get("all_frames_completed") is not True or m.get("cpu_fallback_used") is not False
                    or m.get("frames_completed")!=1):
                raise Failure(503,"Native frame did not complete")
            frames=r.get("frames")
            if not isinstance(frames,list) or len(frames)!=1 or not isinstance(frames[0],dict):
                raise Failure(502,"Nexus native output frame missing")
            f=frames[0]
            expected=sum(OUTPUT_ELEMENTS[c.task])
            # Some existing Nexus builds expose completion metadata only. That is
            # not a typed tensor result; do not turn it into successful inference.
            if (f.get("ok") is not True or f.get("frame_index")!=0 or f.get("device_id")!=0
                    or not digest(f.get("output_sha256")) or not finite_number(f.get("latency_ms"))
                    or f["latency_ms"]<0 or bounded_tensor_count(f.get("output"),expected)!=expected):
                raise Failure(502,"Nexus native tensor/digest not returned")
            latency=m.get("batch_latency_ms")
            work=m.get("batch_work_units")
            if not finite_number(latency) or latency<0 or not finite_number(work) or work<0:
                raise Failure(502,"Nexus native measurements invalid")
            result={"model":"mx3:"+c.name,"task":c.task,"hardware_authority":"native_mx3_pcie",
                    "cpu_fallback_used":False,"job_id":stream,"native_latency_ms":latency,
                    "frames_completed":1,"work_units":work,
                    "frames":[{"output":f["output"],"output_sha256":f["output_sha256"].lower(),"latency_ms":f["latency_ms"]}],
                    "hash_scope":"Nexus reported native stream tensor digest; not independently recomputed"}
        finally:
            try:
                close=json_url(self.base,self.video_path,{"stream_id":stream,"close":True,"frames":[]},timeout=20)
                if result is not None and not (close.get("ok") is True and close.get("closed") is True
                        and close.get("stream_id")==stream):
                    raise Failure(503,"Nexus stream closure unverified")
            except Failure:
                if result is not None:raise
        return result
class Api:
    def __init__(self,backend):self.backend=backend;self.lock=threading.Lock()
    def health(self):
        i=self.backend.inventory(allow_busy=True)
        ready=bool(i["verified"] and i["rows"] and i["completed"]>0)
        return (200 if ready else 503),{"engine":"memryx","status":"ready" if ready else "degraded","hardware_ready":ready,"completed_requests":i["completed"],"capability_count":len(i["rows"]),"busy":bool(i.get("busy")),"cpu_fallback_allowed":False}
    def models(self):
        i=self.backend.inventory(allow_busy=True)
        caps=i["rows"] if i["verified"] and i["completed"]>0 else {}
        return {"object":"list","data":[{"id":key,"object":"model","owned_by":"memryx","engine":"memryx","task":c.task,"input_shape":list(c.shape),"encoding":c.encoding,"hardware_ready":True} for key,c in BY_ID.items() if c.name in caps]}
    def infer(self,data):
        if not isinstance(data,dict) or not set(data)<= {"model","input","request_id"}:raise Failure(422,"Typed MX3 request only")
        # request_id is optional correlation metadata, not an idempotency key.
        model=data.get("model")
        if not isinstance(model,str) or model not in BY_ID:raise Failure(404,"Unknown MX3 model")
        if not self.lock.acquire(blocking=False):raise Failure(409,"MX3 job active")
        try:
            c=BY_ID[model];values=flatten(data.get("input"),c.shape,c.encoding)
            t=time.monotonic();r=self.backend.infer(c,values);r["adapter_wall_ms"]=(time.monotonic()-t)*1000
            return r
        finally:self.lock.release()
def serve(api,port):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self,*a):pass # request contents and private model paths never logged
        def send(self,status,value):
            data=json.dumps(value,separators=(",",":"),allow_nan=False).encode()
            self.send_response(status);self.send_header("Content-Type","application/json");self.send_header("Content-Length",str(len(data)));self.end_headers();self.wfile.write(data)
        def do_GET(self):
            try:
                if self.path=="/health":self.send(*api.health())
                elif self.path=="/v1/models":self.send(200,api.models())
                else:self.send(404,{"error":"Unsupported route"})
            except Failure as e:self.send(e.status,{"error":str(e),"cpu_fallback_used":False})
        def do_POST(self):
            if self.path!="/v1/mx3/infer":self.send(404,{"error":"Unsupported route"});return
            try:
                length=int(self.headers.get("Content-Length","0"))
                if not 0<length<=MAX_BODY:raise Failure(413,"Invalid request size")
                self.send(200,api.infer(json.loads(self.rfile.read(length))))
            except Failure as e:self.send(e.status,{"error":str(e),"cpu_fallback_used":False})
            except (ValueError,TypeError):self.send(422,{"error":"Invalid request"})
    ThreadingHTTPServer(("127.0.0.1",port),Handler).serve_forever()
if __name__=="__main__":
    p=argparse.ArgumentParser();p.add_argument("--backend",choices=("registry","nexus"),required=True);p.add_argument("--upstream-base",required=True);p.add_argument("--port",type=int,default=19001);p.add_argument("--registry-prefix");p.add_argument("--status-path");p.add_argument("--catalog-path");p.add_argument("--video-path");p.add_argument("--nexus-contracts",type=Path,help="Operator-owned intended-purpose manifest if catalog omits input shape/layout")
    a=p.parse_args()
    if a.backend=="registry":
        if not a.registry_prefix:p.error("Explicit --registry-prefix required")
        backend=RegistryBackend(a.upstream_base,a.registry_prefix)
    else:
        if not all((a.status_path,a.catalog_path,a.video_path)):p.error("Explicit Nexus paths required")
        entries=[]
        if a.nexus_contracts:
            try:
                with a.nexus_contracts.open("rb") as f:raw=f.read(MAX_BODY+1)
                if len(raw)>MAX_BODY:raise ValueError("manifest exceeds limit")
                entries=json.loads(raw).get("entries")
                if not isinstance(entries,list):raise ValueError("manifest entries required")
            except (OSError,ValueError,AttributeError):p.error("Invalid operator Nexus contract manifest")
        backend=NexusBackend(a.upstream_base,a.status_path,a.catalog_path,a.video_path,entries)
    serve(Api(backend),a.port)
