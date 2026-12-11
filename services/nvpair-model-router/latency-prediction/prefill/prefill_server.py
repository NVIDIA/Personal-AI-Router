"""Loopback HTTP bridge to the instance-specific prefill predictor."""

import argparse
import csv
import importlib
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from prefill_estimator import PrefillEstimator, RateSample, RateTable, TaskKey


def load_rates(path, *, baseline_fallback=False):
    with open(path, newline="", encoding="utf-8-sig") as source:
        samples = (
            RateSample(
                row["profile_id"],
                int(row["gpu_percent"]) if row["gpu_percent"].strip() else None,
                int(row["cpu_percent"]) if row["cpu_percent"].strip() else None,
                float(row["bandwidth_gbps"]) if row["bandwidth_gbps"].strip() else None,
                float(row["prefill_tps"]),
                row.get("stress_group", ""),
            )
            for row in csv.DictReader(source)
        )
        return RateTable(samples, baseline_fallback=baseline_fallback)


def handler(adapter, rates):
    predictor = PrefillEstimator(
        adapter.prefixes, rates, disabled=adapter.disabled, unsupported=adapter.unsupported
    )

    class PrefillHandler(BaseHTTPRequestHandler):
        def do_POST(self):
            try:
                size = int(self.headers["Content-Length"])
                if not 0 < size <= 32 * 1024 * 1024:
                    self.send_error(413)
                    return
                data = json.loads(self.rfile.read(size))
                key = TaskKey(adapter.originated_from, data["Engine"], data["RunID"], data["ID"])
                host = data["HostUUID"]
                if not all((key.originated_from, key.engine, key.run_id, key.id, host)):
                    raise ValueError("missing task identity")
                if self.path == "/estimate":
                    if "Nanoseconds" in data:
                        duration = data["Nanoseconds"]
                        if type(duration) is not int or duration < 0:
                            raise ValueError("invalid duration")
                        seconds = duration / 1e9
                        predictor.store_prefill(key, host, seconds)
                    else:
                        inputs = adapter.prepare(host, key.engine, data["Model"], data["Request"])
                        seconds = predictor.estimate_and_store_prefill(key, host, **inputs, store=not data.get("Preview", False))
                elif self.path == "/lookup":
                    seconds = predictor.lookup_prefill(key, host)
                elif self.path == "/discard":
                    predictor.discard(key, host)
                    self.send_response(204)
                    self.end_headers()
                    return
                else:
                    self.send_error(404)
                    return
                payload = json.dumps({"Nanoseconds": round(seconds * 1e9)}).encode()
            except (ValueError, KeyError, TypeError, LookupError, NotImplementedError, OSError):
                self.send_error(422, "prefill input or observation unavailable")
                return
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

    return PrefillHandler


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--table", required=True)
    parser.add_argument("--baseline-fallback", action="store_true", help="use same-profile baseline_0 when no joint load bin is available")
    parser.add_argument("--adapter", required=True, help="deployment module exposing create_adapter()")
    parser.add_argument("--port", type=int, default=8262)
    args = parser.parse_args()
    runtime = importlib.import_module(args.adapter).create_adapter()
    with ThreadingHTTPServer(("127.0.0.1", args.port), handler(runtime, load_rates(args.table, baseline_fallback=args.baseline_fallback))) as server:
        server.serve_forever()
