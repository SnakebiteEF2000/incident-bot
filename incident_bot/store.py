"""Where the state lives: a JSON file, or a Kubernetes ConfigMap (no volume needed)."""

import json
import os
import ssl
from pathlib import Path

import aiohttp

from .incidents import State

SERVICE_ACCOUNT = Path("/var/run/secrets/kubernetes.io/serviceaccount")
KEY = "state.json"


class FileStore:
    def __init__(self, path: str):
        self._path = Path(path)

    async def load(self) -> State:
        if not self._path.exists():
            return State()
        return State.from_dict(json.loads(self._path.read_text(encoding="utf-8")))

    async def save(self, state: State) -> None:
        tmp = self._path.with_suffix(".tmp")
        tmp.write_text(json.dumps(state.to_dict()), encoding="utf-8")
        tmp.replace(self._path)


class ConfigMapStore:
    def __init__(self, session: aiohttp.ClientSession, name: str):
        self._session = session
        self._name = name
        self._namespace = (SERVICE_ACCOUNT / "namespace").read_text().strip()
        host, port = os.environ["KUBERNETES_SERVICE_HOST"], os.environ["KUBERNETES_SERVICE_PORT"]
        host = f"[{host}]" if ":" in host else host
        self._url = f"https://{host}:{port}/api/v1/namespaces/{self._namespace}/configmaps"
        self._ssl = ssl.create_default_context(cafile=str(SERVICE_ACCOUNT / "ca.crt"))

    def _request(self, method: str, url: str, content_type: str = "application/json", body=None):
        token = (SERVICE_ACCOUNT / "token").read_text().strip()  # read each time: Kubernetes rotates it
        return self._session.request(
            method,
            url,
            data=json.dumps(body) if body is not None else None,
            headers={"Authorization": f"Bearer {token}", "Content-Type": content_type},
            ssl=self._ssl,
            timeout=aiohttp.ClientTimeout(total=10),
        )

    async def load(self) -> State:
        async with self._request("GET", f"{self._url}/{self._name}") as r:
            if r.status == 404:
                return State()
            r.raise_for_status()
            data = (await r.json()).get("data") or {}
        return State.from_dict(json.loads(data[KEY])) if KEY in data else State()

    async def save(self, state: State) -> None:
        data = {KEY: json.dumps(state.to_dict())}
        patch = "application/merge-patch+json"
        async with self._request("PATCH", f"{self._url}/{self._name}", patch, {"data": data}) as r:
            if r.status != 404:
                r.raise_for_status()
                return
        body = {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": self._name}, "data": data}
        async with self._request("POST", self._url, body=body) as r:
            r.raise_for_status()
