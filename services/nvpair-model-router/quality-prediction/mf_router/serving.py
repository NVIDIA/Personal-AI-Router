"""HTTP serving of the quality predictor: ``POST /v1/quality``.

Request: ``{"queries": ["...", ...], "candidates": ["model", ...] | null,
"on_unknown": "raise" | "skip"}``.  Response: ``{"models": [...], "scores":
[[...], ...], "api_version": 1}``.  Only the standard library is used.
"""

import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from .errors import MFError
from .weights import API_VERSION

MAX_BODY = 16 * 1024 * 1024


class _Server(ThreadingHTTPServer):
    def __init__(self, address, predictor):
        super().__init__(address, _Handler)
        self.predictor = predictor
        self.daemon_threads = True


class _Handler(BaseHTTPRequestHandler):
    server: _Server

    def log_message(self, format, *args):
        pass

    def do_GET(self):
        if self.path == "/health":
            meta = self.server.predictor.meta
            self._write(
                {
                    "status": "ok",
                    "name": meta.get("name"),
                    "models": self.server.predictor.models,
                    "api_version": API_VERSION,
                }
            )
        else:
            self._write({"error": "not found"}, 404)

    def do_POST(self):
        # Drain the body before answering so the client never hits a reset.
        raw = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        if len(raw) > MAX_BODY:
            self._write({"error": "request body too large"}, 413)
            return
        if self.path != "/v1/quality":
            self._write({"error": "not found"}, 404)
            return
        try:
            body = json.loads(raw or b"{}")
            queries = body["queries"]
            if not isinstance(queries, list):
                raise ValueError("queries must be a list of strings")
            scores = self.server.predictor.predict_quality(
                queries,
                candidates=body.get("candidates"),
                on_unknown=body.get("on_unknown", "raise"),
            )
        except KeyError as error:
            self._write({"error": f"missing field {error}"}, 400)
            return
        except (ValueError, TypeError, json.JSONDecodeError) as error:
            self._write({"error": str(error)}, 400)
            return
        except MFError as error:
            self._write(
                {"error": str(error), "type": type(error).__name__}, 422
            )
            return
        self._write(
            {
                "models": scores.models,
                "scores": scores.matrix.tolist(),
                "api_version": API_VERSION,
            }
        )

    def _write(self, payload, status=200):
        encoded = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)


def create_server(predictor, host="127.0.0.1", port=0):
    """Server bound to ``host:port`` (port 0 = any free port); not started."""
    return _Server((host, port), predictor)


def serve(predictor, host="127.0.0.1", port=8200):
    """Serve until interrupted."""
    server = create_server(predictor, host, port)
    print(
        f"mf_router serving on http://{host}:{server.server_address[1]}",
        flush=True,
    )
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
