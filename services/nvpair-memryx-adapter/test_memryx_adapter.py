# SPDX-FileCopyrightText: Copyright (c) 2026 Forgekeeper Studios.
# SPDX-License-Identifier: Apache-2.0

import copy, os, threading, unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch
from verify_proxy import run as verify_proxy, report_teardown
from memryx_adapter import Api,Capability,Failure,RegistryBackend,NexusBackend,CAPS,flatten,safe_base,json_url,nexus_input_contract,nexus_tensor
class SchemaTests(unittest.TestCase):
 def test_typed_tensor_bounds(self):
  self.assertEqual(flatten([[[1,2,3]]],(1,1,3),"rgb8"),[1,2,3])
  for invalid in ([[1,2]],[[[0,1,256]]],[[[1,2,3.5]]],[[[1,2,float('nan')]]]):
   with self.assertRaises(Failure):flatten(invalid,(1,1,3),"rgb8")
 def test_loopback_only(self):
  for origin in ("http://host:9000","http://user:pw@127.0.0.1:9000","http://127.0.0.1:9000/path"):
   with self.assertRaises(ValueError):safe_base(origin)
 def test_non_model_rejected(self):
  with self.assertRaises(Failure):Api(None).infer({"model":"qwen","messages":[]})
 def test_no_advertising_unproven(self):
  class Dummy:
   def inventory(self,allow_busy=False):return {"verified":True,"rows":{"Handpose_estimation_mediapipe_224_224_3_onnx":{}},"completed":0}
  a=Api(Dummy())
  self.assertEqual(a.health()[0],503);self.assertEqual(a.models()["data"],[])
class LoopbackTransportTests(unittest.TestCase):
 def setUp(self):
  self.hits=[]
  hits=self.hits
  class Handler(BaseHTTPRequestHandler):
   def log_message(self,*a):pass
   def do_GET(self):
    hits.append(self.path)
    if self.path.startswith("/redirect/"):
     self.send_response(int(self.path.rsplit("/",1)[-1]))
     self.send_header("Location",f"http://127.0.0.1:{self.server.server_port}/blocked")
     self.end_headers()
    else:
     self.send_response(200)
     self.send_header("Content-Type","application/json")
     self.end_headers()
     self.wfile.write(b'{"ok":true}')
  self.server=ThreadingHTTPServer(("127.0.0.1",0),Handler)
  self.thread=threading.Thread(target=self.server.serve_forever,daemon=True)
  self.thread.start()
  self.addCleanup(self.server.server_close)
  self.addCleanup(self.thread.join,2)
  self.addCleanup(self.server.shutdown)
  self.base=f"http://127.0.0.1:{self.server.server_port}"
 def test_rejects_redirects_without_following(self):
  for code in (301,302,303,307,308):
   with self.assertRaises(Failure):json_url(self.base,f"/redirect/{code}")
  self.assertEqual(self.hits,[f"/redirect/{code}" for code in (301,302,303,307,308)])
 def test_ignores_environment_proxy_even_without_bypass(self):
  with patch.dict(os.environ,{"HTTP_PROXY":"http://127.0.0.1:1","http_proxy":"http://127.0.0.1:1","NO_PROXY":"","no_proxy":""}):
   with patch("urllib.request.proxy_bypass",return_value=False):
    self.assertEqual(json_url(self.base,"/ready"),{"ok":True})
  self.assertEqual(self.hits,["/ready"])
 def test_literal_loopback_and_path_only(self):
  self.assertEqual(safe_base("http://localhost:1234/"),"http://127.0.0.1:1234")
  self.assertEqual(safe_base("http://[::1]:1234"),"http://[::1]:1234")
  for invalid in ("http://127.0.0.1:0","http://127.0.0.1:99999"," http://127.0.0.1","http://127.0.0.1@other","http://localhost.","http://127.0.0.1/?x=y"):
   with self.assertRaises(ValueError):safe_base(invalid)
  for invalid in ("//other/path","/bad#fragment","/bad\\path","/bad\npath"):
   with self.assertRaises(ValueError):json_url(self.base,invalid)
  self.assertEqual(self.hits,[])
class RegistryContractTests(unittest.TestCase):
 def setUp(self):
  self.c=CAPS[0]
  self.pid=42
  self.sha="a"*64
  self.jid="mx3-"+"b"*32
  self.model={"native_key":self.c.registry_key,"name":self.c.name,"sha256":self.sha,
              "worker_pid":self.pid,"present":True,"registration_eligible":True,
              "registered_ready":True,"synthetic_compile_only":False,"consumer_ready":True,
              "ports":{"inport_info":[{"mxa_shape":[224,224,1,3],"raw_dtype":"float32"}]}}
  self.status={"schema":"starframe.mx3.native-registry.v1","stale":False,
               "snapshot_age_s":0.1,"worker_pid":self.pid,"cpu_neural_fallback":False,
               "models":[self.model],"native":{"worker_pid":self.pid,"provider":"mx3",
               "mode":"SHARED","device_id":0,"chip_count":4,"request_active":False,
               "fallback_used":False,"registration_errors":[],"completed_requests":20}}
  self.job={"job_id":self.jid,"receipt_id":self.jid,"capability_id":self.c.registry_capability,
            "state":"completed","provider":"mx3","execution":"mx3-hardware","mode":"SHARED",
            "worker_pid":self.pid,"device_id":0,"dfp_sha256":self.sha,"fallback_used":False,
            "output_count":128,"output_sha256":None,"latency_ms":5.0,"consumer_ready":True,
            "semantic_accuracy_claimed":False,"outputs":[
             {"port":i,"elements":count,"sha256":str(i+1)*64,"finite":True,
              "sample":[0.0]*min(count,8),"private_path":"should not be surfaced"}
             for i,count in enumerate((1,1,63,63))],
            "hand_roi":{"hand_present":True,"presence_raw_logit":1.5,"presence_threshold_raw_logit":0.0,
             "probability_computed":False,"handedness_raw_logit":-1.0,"handedness":"Left",
             "landmarks_normalized_roi":[[0.1,0.2,0.3]]*21,"world_landmarks_raw":[[0.1,0.2,0.3]]*21,
             "world_projection_admitted":False,"full_frame_tracking_admitted":False,
             "cpu_neural_inference":False,"consumer_scope":"private metadata replaced","private_path":"should not be surfaced"}}
  self.after=copy.deepcopy(self.status)
  self.after["native"]["completed_requests"]=21
  self.backend=RegistryBackend("http://127.0.0.1:9001","/api")
 def mocked_infer(self,job=None,readback=None):
  job=self.job if job is None else job
  readback=copy.deepcopy(job) if readback is None else readback
  return self._perform(job,readback)
 def _perform(self,job,readback):
  with patch.object(self.backend,"get",side_effect=[self.status,{"receipt":readback},self.after]):
   with patch.object(self.backend,"post",return_value={"job":job}):
    return self.backend.infer(self.c,[0])
 def test_key_name_shape_are_all_required(self):
  for field,value in (("name","not-the-model"),("native_key","wrong"),("ports",{"inport_info":[{"mxa_shape":[224,224,1,1],"raw_dtype":"float32"}]})):
   with self.subTest(field=field):
    status=copy.deepcopy(self.status);status["models"][0][field]=value
    with patch.object(self.backend,"get",return_value=status):
     self.assertEqual(self.backend.inventory()["rows"],{})
 def test_busy_status_remains_healthy_without_accepting_job(self):
  status=copy.deepcopy(self.status);status["native"]["request_active"]=True
  with patch.object(self.backend,"get",return_value=status):
   api=Api(self.backend)
   status_code,health=api.health()
   self.assertEqual(status_code,200);self.assertTrue(health["busy"])
   self.assertEqual(len(api.models()["data"]),1)
   with self.assertRaises(Failure):self.backend.infer(self.c,[0])
 def test_exact_receipt_allowlist_and_readback(self):
  result=self.mocked_infer()
  self.assertEqual(result["job_id"],self.jid)
  self.assertEqual(result["output_count"],128)
  self.assertEqual(result["hand_roi"]["handedness"],"Left")
  self.assertEqual(result["hand_roi"]["consumer_scope"],"operator-cropped, aligned hand ROI only")
  self.assertNotIn("private_path",result["outputs"][0])
  self.assertNotIn("private_path",result["hand_roi"])
 def test_wrong_capability_rejected(self):
  job=copy.deepcopy(self.job);job["capability_id"]="different"
  with self.assertRaises(Failure):self.mocked_infer(job)
 def test_wrong_port_extent_rejected(self):
  job=copy.deepcopy(self.job);job["outputs"][2]["elements"]=62;job["output_count"]=127
  with self.assertRaises(Failure):self.mocked_infer(job)
 def test_generic_proxy_helper_omits_private_metadata(self):
  result=self.mocked_infer()
  model="mx3:"+self.c.name
  health={"engine":"memryx","hardware_ready":True,"cpu_fallback_allowed":False,"busy":False}
  catalog={"data":[{"id":model,"hardware_ready":True,"task":self.c.task,"input_shape":list(self.c.shape),"encoding":"rgb8"}]}
  with patch("verify_proxy.json_url",side_effect=[health,catalog,result]):
   summary=verify_proxy("http://127.0.0.1:19000",model,[0]*(224*224*3))
  self.assertEqual(summary["landmark_count"],21)
  self.assertEqual(summary["output_count"],128)
  for key in ("job_id","receipt_id","worker_pid","hand_roi","outputs","output_sha256"):
   self.assertNotIn(key,summary)
 def test_consumer_readback_disagreement_rejected(self):
  readback=copy.deepcopy(self.job);readback["hand_roi"]["handedness"]="Right"
  with self.assertRaises(Failure):self.mocked_infer(readback=readback)
class NexusContractTests(unittest.TestCase):
 def setUp(self):
  self.row={"path":"C:/operator/dfps/model.dfp","relative_path":"models/model.dfp"}
  self.c=Capability("operator-model","hand","hand_landmarks",(2,2,3),"mx3.hand_landmarks_roi","rgb8")
  self.values=list(range(12))
 def contract(self,layout,shape):
  return {"path":"models/model.dfp","input_contract":{"layout":layout,"shape":shape,"dtype":"float32"}}
 def test_explicit_nhwc_and_nchw_layout(self):
  nhwc=nexus_input_contract(self.row,self.c,[self.contract("NHWC",[1,2,2,3])])
  nchw=nexus_input_contract(self.row,self.c,[self.contract("NCHW",[1,3,2,2])])
  self.assertEqual(nexus_tensor(self.c,self.values,nhwc)[0][1][0],[v/255 for v in (6,7,8)])
  self.assertEqual(nexus_tensor(self.c,self.values,nchw)[0][2][1],[v/255 for v in (8,11)])
 def test_missing_unknown_or_conflicting_layout_fails(self):
  for entries in ([],[self.contract("other",[1,2,2,3])],[self.contract("NHWC",[1,3,2,2])],
                  [self.contract("NHWC",[1,2,2,3]),self.contract("NCHW",[1,3,2,2])]):
   with self.assertRaises(Failure):nexus_input_contract(self.row,self.c,entries)
  row={**self.row,"input_contract":{"layout":"NCHW","shape":[1,3,2,2],"dtype":"float32"}}
  with self.assertRaises(Failure):nexus_input_contract(row,self.c,[self.contract("NHWC",[1,2,2,3])])
 def test_metadata_only_completion_never_becomes_tensor_success(self):
  backend=NexusBackend("http://127.0.0.1:9000","/status","/catalog","/video")
  row={**self.row,"validated_layout":"NHWC"}
  calls=[]
  def upstream(base,path,body,timeout):
   calls.append(body)
   if body.get("close"):
    return {"ok":True,"closed":True,"stream_id":body["stream_id"]}
   return {"ok":True,"stream_id":body["stream_id"],"dfp_path":row["path"],
           "provider":"mx3-native-hardware","hardware_authority":"native_mx3_pcie","cpu_fallback_used":False,
           "metrics":{"native_execution_confirmed":True,"all_frames_completed":True,
                      "cpu_fallback_used":False,"frames_completed":1,"batch_latency_ms":1.0,"batch_work_units":128},
           "frames":[{"ok":True,"frame_index":0,"device_id":0,"output_elements":128,"latency_ms":1.0}]}
  with patch.object(backend,"inventory",return_value={"verified":True,"rows":{self.c.name:row}}):
   with patch("memryx_adapter.json_url",side_effect=upstream):
    with self.assertRaises(Failure):backend.infer(self.c,self.values)
  self.assertEqual(len(calls),2);self.assertTrue(calls[1]["close"])
class ProofTeardownTests(unittest.TestCase):
 def test_result_preserved_and_full_proof_fails_for_nonzero_child_exit(self):
  delivered={"landmark_count":21,"output_count":128,"typed_workload_lifecycle_observed":True}
  result=report_teardown(delivered,1,True)
  self.assertEqual(result["landmark_count"],21)
  self.assertTrue(result["typed_workload_lifecycle_observed"])
  self.assertEqual(result["proxy_exit_code"],1)
  self.assertTrue(result["isolated_listener_released"])
  self.assertFalse(result["teardown_clean"])
  self.assertFalse(result["full_proof_success"])
  self.assertTrue(report_teardown(delivered,0,True)["full_proof_success"])
  self.assertFalse(report_teardown(delivered,0,False)["full_proof_success"])
if __name__=="__main__":unittest.main()
