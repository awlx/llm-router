"""Local end-to-end smoke test. Requires Go, OpenSSL and HAProxy."""

import contextlib
import http.client
import json
import os
import select
from pathlib import Path
import socket
import ssl
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
HOST = "127.0.0.1"


def ports():
    with contextlib.ExitStack() as stack:
        sockets = [stack.enter_context(socket.socket()) for _ in range(7)]
        for sock in sockets:
            sock.bind((HOST, 0))
        return [sock.getsockname()[1] for sock in sockets]


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def test(directory, stack):
    api, rpc, public, local, model, second, metrics = ports()
    binary = directory / "llm-router"
    subprocess.run(["go", "build", "-o", binary, "./cmd/llm-router"], cwd=ROOT, check=True)
    subprocess.run([
        "openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
        "-nodes", "-days", "1", "-subj", "/CN=localhost", "-addext", f"subjectAltName=IP:{HOST}",
        "-keyout", "key.pem", "-out", "cert.pem",
    ], cwd=directory, check=True)
    cert = directory / "cert.pem"
    pem = directory / "hub.pem"
    pem.write_bytes(cert.read_bytes() + (directory / "key.pem").read_bytes())
    proxy = (ROOT / "examples/haproxy/hub.cfg").read_text()
    proxy = proxy.replace("bind :443", f"bind {HOST}:{public}").replace("/etc/haproxy/certs/hub.pem", str(pem))
    proxy = proxy.replace(":9095", f":{rpc}").replace(":1234", f":{api}")
    proxy = proxy.replace("hub.example.org:443", f"{HOST}:{public}")
    (directory / "haproxy.cfg").write_text(proxy)
    subprocess.run(["haproxy", "-c", "-f", "haproxy.cfg"], cwd=directory, check=True)

    def launch(*args, **env):
        proc = subprocess.Popen(args, cwd=directory, env={**os.environ, **env}, stdout=subprocess.DEVNULL)
        stack.callback(stop, proc)
        return proc

    def add(role, *args, name="example"):
        return subprocess.check_output(
            [binary, role, "add", "-file", role + ".json", "-name", name, *args],
            cwd=directory, text=True,
        ).strip()

    user = add("users", "-models", "demo")
    node = add("contributors", "-models", "*")
    peer = add("contributors", "-models", "remote", name="peer")
    sponsor = add("sponsors")
    (directory / "hub.json").write_text(json.dumps({
        "listen": f"{HOST}:{api}",
        "hub": {"listen": f"{HOST}:{rpc}", "users_file": "users.json",
                "contributors_file": "contributors.json", "heartbeat_timeout_seconds": 3},
    }))
    (directory / "node.json").write_text(json.dumps({
        "listen": f"{HOST}:{local}", "discovery_interval_seconds": 1,
        "endpoints": [{"name": "local", "url": f"http://{HOST}:{model}"}],
        "contributor": {"hub": f"{HOST}:{public}", "ca_file": "cert.pem", "pin_file": "hub.pin", "api_key_env": "TEST_NODE",
                        "max_in_flight": 1, "offer_models": ["*"], "sponsor_file": "sponsors.json"},
    }))
    def start_model(port, name):
        launch(sys.executable, ROOT / "local-test/mock_model_server.py", str(port), name, HOST)
        for _ in range(50):
            try:
                with socket.create_connection((HOST, port), timeout=1):
                    return
            except ConnectionRefusedError:
                time.sleep(0.1)
        raise RuntimeError("model did not start")

    start_model(model, "demo")
    launch(binary, "-config", "hub.json")
    launch("haproxy", "-db", "-f", "haproxy.cfg")
    context = ssl.create_default_context(cafile=str(cert))

    def request(key, path="/v1/models", body=None, messages=False):
        conn = http.client.HTTPSConnection(HOST, public, timeout=4, context=context)
        headers = {"Host": "hub.example.org", "Content-Type": "application/json"}
        if key and messages:
            headers["x-api-key"] = key
        elif key:
            headers["Authorization"] = "Bearer " + key
        try:
            conn.request("GET" if body is None else "POST", path, body, headers)
            response = conn.getresponse()
            return response.status, response.read()
        finally:
            conn.close()

    def wait_for(status):
        for _ in range(100):
            try:
                if request(sponsor)[0] == status:
                    return
            except ConnectionRefusedError:
                pass
            time.sleep(0.1)
        raise RuntimeError(f"sponsored user did not reach HTTP {status}")

    for _ in range(50):
        try:
            if request(None)[0] == 401:
                break
        except ConnectionRefusedError:
            pass
        time.sleep(0.1)
    flags = ["-address", f"{HOST}:{public}", "-ca-file", "cert.pem"]
    pin = subprocess.check_output([binary, "hub", "inspect", *flags], cwd=directory, text=True).strip()
    subprocess.run([binary, "hub", "enroll", *flags, "-pin", pin, "-file", "hub.pin"], cwd=directory, check=True)
    # The outbound-only mode must work even if the HTTP port is already occupied.
    occupied = stack.enter_context(socket.socket())
    occupied.bind((HOST, local))
    occupied.listen()
    contributor = launch(binary, "contribute", "-config", "node.json", "-metrics-listen", f"{HOST}:{metrics}", TEST_NODE=node)
    wait_for(200)
    assert request(None)[0] == request(node)[0] == 401
    assert request(user, "/metrics")[0] == 403
    assert [m["id"] for m in json.loads(request(user)[1])["data"]] == ["demo"]
    for key in (user, sponsor):
        status, body = request(key, "/v1/chat/completions", '{"model":"demo"}')
        assert status == 200 and b"ok-from-demo" in body
    for method, path, expected in [("GET", "/metrics", 200), ("HEAD", "/metrics", 200),
                                   ("GET", "/v1/models", 404), ("GET", "/health", 404),
                                   ("POST", "/v1/chat/completions", 404)]:
        conn = http.client.HTTPConnection(HOST, metrics, timeout=4)
        conn.request(method, path)
        response = conn.getresponse()
        data = response.read()
        conn.close()
        assert response.status == expected, (method, path, response.status)
        if method == "GET" and path == "/metrics":
            assert b'llm_router_contributor_connected 1' in data
            assert b'llm_router_contributor_requests_total{code="200",endpoint="local",model="demo",outcome="completed",route="/v1/chat/completions"} 2' in data.splitlines()
            assert b'llm_router_requests_total{' not in data
    prompt = '{"model":"demo","max_tokens":8,"messages":[{"role":"user","content":"Hello"}]}'
    assert request(user, "/v1/chat/completions", prompt, messages=True)[0] == 401
    status, body = request(user, "/v1/messages/count_tokens", prompt, messages=True)
    assert status == 200 and json.loads(body)["input_tokens"] > 0
    status, body = request(user, "/v1/messages", prompt, messages=True)
    assert status == 200 and json.loads(body)["content"] == [{"type": "text", "text": "ok-from-demo"}]
    stop(contributor)
    wait_for(401)
    assert json.loads(request(user)[1])["data"] == []
    quick = [binary, "contribute", "-hub", f"{HOST}:{public}", "-endpoint", f"http://{HOST}:{model}",
             "-name", "personal", "-models", "demo", "-state", "state", "-ca-file", "cert.pem"]
    for first in (True, False):
        proc = subprocess.Popen(quick, cwd=directory, stdout=subprocess.PIPE,
                                env={**os.environ, "LLM_HUB_KEY": node, "LLM_HUB_PIN": pin})
        stack.callback(stop, proc)
        if first:
            assert select.select([proc.stdout], [], [], 5)[0], "missing one-time key"
            sponsor = proc.stdout.readline().decode().strip()
            assert sponsor.startswith("lr-sponsor-")
        wait_for(200)
        assert request(sponsor, "/v1/chat/completions", '{"model":"demo"}')[0] == 200
        stop(proc)
        assert proc.stdout.read() == b"", "unexpected additional key output"
        wait_for(401)
    occupied.close()
    start_model(second, "remote")
    launch(binary, "contribute", "-hub", f"{HOST}:{public}", "-endpoint", f"http://{HOST}:{second}",
           "-name", "peer", "-models", "remote", "-state", "peer", "-ca-file", "cert.pem",
           LLM_HUB_KEY=peer, LLM_HUB_PIN=pin)
    launch(binary, "-config", "node.json", "-import-models", "*", TEST_NODE=node)
    for _ in range(100):
        try:
            conn = http.client.HTTPConnection(HOST, local, timeout=4)
            conn.request("GET", "/v1/models")
            ids = sorted(m["id"] for m in json.loads(conn.getresponse().read())["data"])
            conn.close()
            if ids == ["demo", "hub/remote"]:
                break
        except ConnectionRefusedError:
            pass
        time.sleep(0.1)
    else:
        raise RuntimeError("imported model missing from local API")
    conn = http.client.HTTPConnection(HOST, local, timeout=5)
    conn.request("POST", "/v1/chat/completions", '{"model":"hub/remote"}')
    response = conn.getresponse()
    assert response.status == 200 and b"ok-from-remote" in response.read()
    conn.close()
    conn = http.client.HTTPConnection(HOST, local, timeout=5)
    conn.request("POST", "/v1/messages", prompt.replace('"demo"', '"hub/remote"'))
    reply = conn.getresponse()
    assert reply.status == 200 and json.loads(reply.read())["content"][0]["text"] == "ok-from-remote"
    conn.close()
    print("PASS: TLS, HAProxy, gRPC, discovery, sponsored inference, disconnect, restart and model import")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as cleanup:
        test(Path(tmp), cleanup)
