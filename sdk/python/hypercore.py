"""Dependency-free client for the local Hypercore HTTP API."""
import base64
import http.client
import json
from urllib.parse import quote
from uuid import UUID


class Hypercore:
    def __init__(self, token, port=8002, timeout=130):
        self.token = token.strip()
        self.port = port
        self.timeout = timeout

    def _request(self, method, path, body=None, content_type="application/json", collection="vms"):
        conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=self.timeout)
        try:
            conn.request(method, "/v1/" + collection + path, body=body, headers={
                "Authorization": "Bearer " + self.token, "Content-Type": content_type})
            resp = conn.getresponse()
            payload = resp.read()
            if not 200 <= resp.status < 300:
                raise RuntimeError(f"Hypercore HTTP {resp.status}: {payload.decode(errors='replace').strip()}")
            return payload
        finally:
            conn.close()

    def create(self, restore_pool=""):
        return json.loads(self._request("POST", "", json.dumps({"restore_pool": restore_pool}).encode()))["id"]

    def create_group(self, count, restore_pool=""):
        body = json.dumps({"count": count, "restore_pool": restore_pool}).encode()
        return json.loads(self._request("POST", "", body, collection="groups"))["ids"]

    def list(self):
        return json.loads(self._request("GET", ""))["ids"]

    def exec(self, vm, argv):
        result = json.loads(self._request("POST", f"/{UUID(vm)}/exec",
                                          json.dumps({"argv": argv}).encode()))
        return (result["exit_code"], base64.b64decode(result["stdout"]),
                base64.b64decode(result["stderr"]))

    def write_file(self, vm, path, data):
        self._request("PUT", f"/{UUID(vm)}/files?path={quote(path, safe='')}",
                      data, "application/octet-stream")

    def read_file(self, vm, path):
        return self._request("GET", f"/{UUID(vm)}/files?path={quote(path, safe='')}")

    def delete(self, vm):
        self._request("DELETE", f"/{UUID(vm)}")
