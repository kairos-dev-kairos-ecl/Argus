# /// script
# requires-python = ">=3.10"
# dependencies = ["psycopg[binary]==3.2.9", "clickhouse-driver==0.2.9"]
# ///
"""
Runs a command with a real Argus server, for the tests that need one.

It builds the server from this repository and starts it on free ports with a database
of its own on the servers named by ARGUS_TEST_POSTGRES_DSN and
ARGUS_TEST_CLICKHOUSE_DSN. It does the first-run setup and removes everything when the
command has ended. The command gets ARGUS_TEST_SERVER_URL, ARGUS_TEST_APP_ID,
ARGUS_TEST_API_KEY and ARGUS_TEST_ACCESS_TOKEN.

    uv run --no-project sdk/tests/with_server.py python -m pytest sdk/tests/test_server.py
"""

import json
import os
import pathlib
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
from http.cookiejar import CookieJar
from urllib.parse import urlsplit

import psycopg
from clickhouse_driver import Client

ROOT = pathlib.Path(__file__).resolve().parents[2]
APP_ID = "sdk-test"


def free_address():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return "127.0.0.1:%d" % s.getsockname()[1]


def wait_for_setup_code(server, log):
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        for line in log.read_text(encoding="utf-8", errors="replace").splitlines():
            try:
                code = json.loads(line).get("setup_code")
            except (ValueError, AttributeError):
                continue
            if code:
                return code
        if server.poll() is not None:
            sys.exit("The server exited:\n" + log.read_text(encoding="utf-8", errors="replace"))
        time.sleep(0.1)
    sys.exit("The server did not start in time")


def set_up(url, code):
    """Creates the first user and app. Returns the API key and an access token."""
    browser = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(CookieJar()))
    for _ in range(100):
        try:
            csrf = browser.open(url + "/api/v1/auth/csrf-token", timeout=15).headers["X-CSRF-Token"]
            break
        except OSError:
            time.sleep(0.1)
    else:
        sys.exit("The server does not listen")
    body = {"setup_code": code, "email": "admin@example.com", "password": secrets.token_urlsafe(24) + "-Aa1",
            "display_name": "Admin", "instance_name": "Test", "app_name": "SDK test", "app_id": APP_ID}
    request = urllib.request.Request(url + "/api/v1/auth/setup", json.dumps(body).encode(),
                                     {"Content-Type": "application/json", "X-CSRF-Token": csrf})
    answer = json.load(browser.open(request, timeout=30))
    return answer["api_key"], answer["access_token"]


def main():
    if len(sys.argv) < 2:
        sys.exit(__doc__)
    postgres = urlsplit(os.environ["ARGUS_TEST_POSTGRES_DSN"])
    clickhouse = urlsplit(os.environ["ARGUS_TEST_CLICKHOUSE_DSN"])
    name = "argus_test_" + secrets.token_hex(8)
    home = pathlib.Path(tempfile.mkdtemp(prefix="argus-sdk-test-"))
    server = None
    with psycopg.connect(postgres.geturl(), autocommit=True) as pg, Client.from_url(clickhouse.geturl()) as ch:
        try:
            program = home / ("argus.exe" if os.name == "nt" else "argus")
            subprocess.run(["go", "build", "-o", str(program), "./cmd/argus"], cwd=ROOT, check=True)
            pg.execute(f"CREATE DATABASE {name}")
            ch.execute(f"CREATE DATABASE {name}")

            address, log = free_address(), home / "server.log"
            env = {k: v for k, v in os.environ.items() if not k.upper().startswith("ARGUS_")}
            env.update({
                "HOME": str(home), "USERPROFILE": str(home),
                "ARGUS_SERVER_HTTP_ADDR": address,
                "ARGUS_SERVER_METRICS_ADDR": free_address(),
                "ARGUS_DATABASE_POSTGRES_DSN": postgres._replace(path="/" + name).geturl(),
                "ARGUS_DATABASE_CLICKHOUSE_DSN": clickhouse._replace(path="/" + name).geturl(),
                "ARGUS_REDIS_ADDR": "127.0.0.1:1",
                "ARGUS_AUTH_BREACH_CHECK_URL": "http://127.0.0.1:1/",  # never the real service
            })
            with log.open("wb") as output:
                server = subprocess.Popen([str(program), "api"], cwd=home, env=env, stdout=output, stderr=output)
            code = wait_for_setup_code(server, log)
            key, token = set_up("http://" + address, code)
            result = subprocess.run(sys.argv[1:], env={
                **os.environ, "ARGUS_TEST_SERVER_URL": "http://" + address, "ARGUS_TEST_APP_ID": APP_ID,
                "ARGUS_TEST_API_KEY": key, "ARGUS_TEST_ACCESS_TOKEN": token}).returncode
            if key in log.read_text(encoding="utf-8", errors="replace"):
                print("The API key is in the log of the server", file=sys.stderr)
                result = 1
        finally:
            if server:
                server.kill()
                server.wait()
            pg.execute(f"DROP DATABASE IF EXISTS {name} WITH (FORCE)")
            ch.execute(f"DROP DATABASE IF EXISTS {name} SYNC")
            shutil.rmtree(home, ignore_errors=True)
    sys.exit(result)


if __name__ == "__main__":
    main()
