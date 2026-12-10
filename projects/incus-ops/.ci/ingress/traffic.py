"""Disposable origins, test issuer and request assertions for ADR-036."""

import base64
import http.client
import http.cookies
import http.server
import json
import pathlib
import socket
import ssl
import subprocess
import sys
import threading
import time
import urllib.parse


ISSUER = "https://login.example.test:8443"
CALLBACKS = {
    "mail-client": "https://mail.example.test/oauth2/callback",
    "console-client": "https://console.example.test/oauth2/callback",
    "shared-client": "https://shared.example.test/oauth2/callback",
}


def b64(data):
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def prepare(root):
    def secret(name, values, kind="Opaque"):
        return {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": name, "namespace": "default"},
            "type": kind,
            "data": {key: base64.b64encode(val).decode() for key, val in values.items()},
        }

    secrets = [
        secret("server-tls", {
            "tls.crt": (root / "server.pem").read_bytes(),
            "tls.key": (root / "server.key").read_bytes(),
        }, "kubernetes.io/tls"),
        secret("device-ca", {"ca.crt": (root / "ca.pem").read_bytes()}),
        secret("browser-secrets", {"client-secret": b"synthetic-client-secret"}),
        secret("proxy-api-keys", {"fixture": b"synthetic-api-key"}),
        secret("mail-origin-credential", {"credential": b"Bearer fixture-origin-credential"}),
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {"name": "origin-ca", "namespace": "default"},
            "data": {"ca.crt": (root / "ca.pem").read_text()},
        },
    ]
    (root / "resources" / "secrets.yaml").write_text(
        "\n---\n".join(json.dumps(secret) for secret in secrets)
    )

    # Sign valid and invalid-claim JWTs with the ephemeral origin key.
    modulus = subprocess.check_output(
        ["openssl", "rsa", "-in", str(root / "server.key"), "-noout", "-modulus"],
        text=True,
    ).strip().split("=", 1)[1]
    (root / "jwks.json").write_text(json.dumps({"keys": [{
        "kty": "RSA", "alg": "RS256", "kid": "fixture",
        "n": b64(bytes.fromhex(modulus)), "e": "AQAB",
    }]}))
    for label, email, tier in [("allow", "allowed@example.test", "admin"), ("deny", "denied@example.test", "guest")]:
        header = b64(b'{"alg":"RS256","kid":"fixture"}')
        payload = b64(json.dumps({
            "iss": ISSUER, "aud": "metrics-reader", "email": email, "tier": tier,
            "exp": int(time.time()) + 600,
        }).encode())
        data = (header + "." + payload).encode()
        signature = subprocess.check_output(
            ["openssl", "dgst", "-sha256", "-sign", str(root / "server.key")],
            input=data,
        )
        (root / f"{label}.jwt").write_text(data.decode() + "." + b64(signature))


class Origin(http.server.BaseHTTPRequestHandler):
    jwks = b""

    def send(self, body, status=200, location=None):
        self.send_response(status)
        if location:
            self.send_header("Location", location)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if body:
            self.wfile.write(body)

    def do_GET(self):
        target = urllib.parse.urlsplit(self.path)
        if target.path == "/jwks":
            self.send(self.jwks)
        elif target.path == "/auth":
            params = urllib.parse.parse_qs(target.query)
            client = params.get("client_id", [""])[0]
            callback = params.get("redirect_uri", [""])[0]
            if CALLBACKS.get(client) != callback or "state" not in params:
                self.send(b"", 400)
                return
            query = urllib.parse.urlencode({"state": params["state"][0], "code": client})
            self.send(b"", 302, f"{callback}?{query}")
        else:
            body = {key: self.headers.get(key) for key in ["Authorization", "Cookie", "X-Id-Token"]}
            self.send(json.dumps(body).encode())

    def do_POST(self):
        data = self.rfile.read(int(self.headers.get("Content-Length", "0"))).decode()
        values = urllib.parse.parse_qs(data)
        code = values.get("code", [""])[0]
        if self.path != "/token" or code not in CALLBACKS or values.get("redirect_uri") != [CALLBACKS[code]]:
            self.send(b"", 400)
            return
        self.send(json.dumps({
            "access_token": "fixture-" + code, "token_type": "Bearer", "expires_in": 180,
            "refresh_token": "fixture-refresh-token",
        }).encode())


def origin(root):
    def echo_udp():
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
            sock.bind(("0.0.0.0", 8081))
            while True:
                data, peer = sock.recvfrom(1024)
                sock.sendto(b"udp:" + data, peer)

    Origin.jwks = (root / "jwks.json").read_bytes()
    plain = http.server.ThreadingHTTPServer(("0.0.0.0", 8080), Origin)
    secure = http.server.ThreadingHTTPServer(("0.0.0.0", 8443), Origin)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(root / "server.pem", root / "server.key")
    secure.socket = tls.wrap_socket(secure.socket, server_side=True)
    threading.Thread(target=echo_udp, daemon=True).start()
    threading.Thread(target=secure.serve_forever, daemon=True).start()
    plain.serve_forever()


def request(host, port, path="/", *, tls=None, headers=None, address="edge"):
    with socket.create_connection((address, port), timeout=3) as sock:
        connection = tls.wrap_socket(sock, server_hostname=host) if tls else sock
        with connection:
            raw = f"GET {path} HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\n"
            for name, value in (headers or {}).items():
                raw += f"{name}: {value}\r\n"
            connection.sendall((raw + "\r\n").encode())
            response = http.client.HTTPResponse(connection)
            response.begin()
            return response.status, response.headers, response.read()


def expect(status, response):
    assert response[0] == status, (status, response[0], response[2])
    return response


def check_browser(host, path, tls, token):
    cookies = http.cookies.SimpleCookie()

    def browser(path):
        response = request(host, 18442, path, tls=tls, headers={
            "Cookie": "; ".join(f"{key}={value.value}" for key, value in cookies.items())
        })
        for item in response[1].get_all("Set-Cookie", []):
            cookies.load(item)
        return response

    _, headers, _ = expect(302, browser(path))
    authorize = urllib.parse.urlsplit(headers["Location"])
    assert authorize.netloc == "login.example.test:8443", authorize.netloc
    _, headers, _ = expect(302, request(
        "login.example.test", 8443, authorize.path + "?" + authorize.query,
        tls=tls, address="login.example.test",
    ))
    callback = urllib.parse.urlsplit(headers["Location"])
    assert callback.hostname == host and callback.path == "/oauth2/callback", callback.path
    expect(302, browser(callback.path + "?" + callback.query))
    _, _, body = expect(200, browser(path))
    origin_headers = json.loads(body)
    assert origin_headers["Authorization"] == token, origin_headers
    assert origin_headers["Cookie"] is None, origin_headers
    if host in ("mail.example.test", "shared.example.test"):
        _, _, body = expect(200, browser("/api"))
        headers = json.loads(body)
        assert headers["Cookie"] is None and headers["Authorization"] is None, headers
    if host == "shared.example.test":
        _, headers, _ = expect(302, browser("/"))
        assert urllib.parse.urlsplit(headers["Location"]).path == "/app", headers["Location"]
    print(f"{host} OIDC callback and origin credential scope passed", flush=True)


def probe(root):
    tls = ssl.create_default_context(cafile=root / "ca.pem")
    device = ssl.create_default_context(cafile=root / "ca.pem")
    device.load_cert_chain(root / "client.pem", root / "client.key")
    for _ in range(60):
        try:
            if request("proxy.example.test", 18079)[0] == 401:
                break
        except OSError:
            pass
        time.sleep(1)
    else:
        raise AssertionError("gateway did not serve its generated management deny route")

    expect(404, request("proxy.example.test", 18079, "/admin"))
    for header in ["Authorization", "X-Api-Key", "X-Goog-Api-Key"]:
        expect(200, request("proxy.example.test", 18079, headers={header: "synthetic-api-key"}))
    print("Management deny and API key checks passed", flush=True)

    expect(200, request("origin.example.test", 18080))
    expect(200, request("passthrough.example.test", 18443, tls=tls))
    try:
        request("unclaimed.example.test", 18443, tls=tls)
    except OSError:
        pass
    else:
        raise AssertionError("unclaimed SNI reached the TLS backend")
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as udp:
        udp.settimeout(3)
        udp.sendto(b"datagram", ("edge", 18081))
        assert udp.recvfrom(1024)[0] == b"udp:datagram"
    print("TCP stream, UDP datagram and TLS-passthrough SNI checks passed", flush=True)

    expect(200, request("mail.example.test", 18442, "/api", tls=tls))
    _, headers, _ = expect(302, request("mail.example.test", 18442, "/old", tls=tls))
    assert urllib.parse.urlsplit(headers["Location"]).path == "/ui"
    check_browser("mail.example.test", "/ui", tls, "Bearer fixture-origin-credential")
    check_browser("console.example.test", "/", tls, "Bearer fixture-console-client")
    check_browser("shared.example.test", "/app", tls, "Bearer fixture-shared-client")
    print("Shared-session token scope: only the granted route receives the access token", flush=True)

    expect(200, request("scoped.example.test", 18442, "/open", tls=tls))
    expect(403, request("scoped.example.test", 18442, "/closed", tls=tls))
    expect(401, request("scoped.example.test", 18442, "/open", tls=tls, headers={"X-Id-Token": "not-a-jwt"}))
    expect(403, request("scoped.example.test", 18442, "/closed", tls=tls, headers={
        "X-Id-Token": (root / "deny.jwt").read_text(),
    }))
    expect(200, request("scoped.example.test", 18442, "/closed", tls=tls, headers={
        "X-Id-Token": (root / "allow.jwt").read_text(),
    }))
    print("Referenced native SecurityPolicy enforced optional JWT with CEL", flush=True)

    expect(401, request("metrics.example.test", 18442, "/metrics", tls=tls))
    expect(403, request("metrics.example.test", 18442, "/metrics", tls=tls, headers={
        "X-Id-Token": (root / "deny.jwt").read_text(),
    }))
    _, _, body = expect(200, request("metrics.example.test", 18442, "/metrics", tls=tls, headers={
        "X-Id-Token": (root / "allow.jwt").read_text(), "Cookie": "origin=should-be-stripped",
    }))
    assert json.loads(body)["X-Id-Token"] is None and json.loads(body)["Cookie"] is None
    print("JWT authentication, private claim denial and upstream stripping passed", flush=True)

    try:
        response = request("device.example.test", 18444, tls=tls)
    except OSError:
        pass
    else:
        expect(403, response)
    expect(200, request("device.example.test", 18444, tls=device))
    print("Verified client certificate required on the device listener", flush=True)


if __name__ == "__main__":
    action, directory = sys.argv[1:]
    {"prepare": prepare, "origin": origin, "probe": probe}[action](pathlib.Path(directory))
