"""What a refusing worker prints, exactly.

The runner acts on three of these refusals: a busy host is asked again, a node
still on its previous images is one the rollout has not reached, and a mining
resume that finds no lease is a pause that never arrived. It recognises them by
the text below, so that text is the contract: refusals.json holds it, this
suite proves each line against the worker's own main(), and the Go tests read
the same file (internal/node and internal/lifecycle).
"""
import contextlib
import fcntl
import io
import json
from pathlib import Path
import tempfile
import types
import unittest
from unittest import mock

from test_worker import node_request, request

NODE = Path(__file__).parents[1]
FIXTURE = json.loads(Path(__file__).with_name("refusals.json").read_text())
RUNNING, OTHER = "sha256:" + "1" * 64, "sha256:" + "2" * 64


def composed(name, *parts):
    """A worker as node.go's workerScript composes it, entry point not yet called."""
    scope = {"__name__": name}
    exec("\n".join((NODE / part).read_text() for part in parts), scope)
    return scope


BASE = composed("dashnet_worker", "worker.py")
OBSERVATION = composed("dashnet_observation", "worker.py", "observer.py")
UPGRADE = composed("dashnet_upgrade", "worker.py", "observer.py", "upgrade.py")
MINING = composed("dashnet_mining", "worker.py", "observer.py", "mining.py")


def printed(scope, q, busy=False, image=RUNNING, services=(), running=True):
    """Run the script's own main() on a host that has only Docker replaced."""
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)

        class Host(scope["Worker"]):
            def __init__(self, q):
                super().__init__(q, root, root / "lock")

            def verify_instance(self):
                pass

            def owned(self):
                pass

            def inspect_container(self, service):
                return dict(Id="f" * 64, Image=RUNNING, RestartCount=0, State=dict(Running=running))

            def docker(self, *args, **kwargs):
                assert args[:2] == ("image", "inspect"), args
                return json.dumps([dict(Id=image, Architecture="amd64", Os="linux")])

        if services:
            (root / "dashmate").mkdir()
            (root / "dashmate/.dashnet-compose.json").write_text(json.dumps(dict(services={s: {} for s in services})))
        out = io.StringIO()
        stdin = types.SimpleNamespace(buffer=io.BytesIO(json.dumps(q).encode()))
        with contextlib.ExitStack() as stack:
            if busy:
                # Another worker (a health sample, say) holds the host lock.
                held = stack.enter_context(open(root / "lock", "a"))
                fcntl.flock(held, fcntl.LOCK_EX)
            stack.enter_context(mock.patch.dict(scope, Worker=Host))
            stack.enter_context(mock.patch("sys.stdin", stdin))
            stack.enter_context(contextlib.redirect_stdout(out))
            try:
                scope["main"]()
            except SystemExit as stop:
                assert stop.code == 1, stop.code
            else:
                raise AssertionError("the worker did not refuse: " + out.getvalue())
        return out.getvalue().strip()


def plain(action, q=None):
    q = q or request()
    q["action"] = action
    return q


def core_upgrade():
    q = plain("upgrade-apply")
    pins = {v["component"]: v["pinned"] for v in q["target"]["images"]}
    q["upgrade"] = {"scope": "core", "from": pins, "to": dict(pins, core=pins["core"][:-1] + "e")}
    return q


def mining(action):
    q = plain(action)
    q["miningControl"] = dict(operationId="e" * 64, containerId="f" * 64)
    return q


CASES = {
    # A busy host refuses every worker before anything runs. The mining worker
    # does not catch its lock: the exception's name is the reason.
    "host-busy": lambda: printed(BASE, plain("render"), busy=True),
    "upgrade-host-busy": lambda: printed(UPGRADE, core_upgrade(), busy=True),
    "mining-host-busy": lambda: printed(MINING, mining("rollout-mining-status"), busy=True),
    # A resume that finds no lease of this operation on the miner host.
    "mining-never-paused": lambda: printed(MINING, mining("rollout-mining-resume")),
    # A node whose running image is not the one it is asked about.
    "core-image-drift": lambda: printed(OBSERVATION, plain("core-status"), image=OTHER),
    "platform-image-drift": lambda: printed(
        OBSERVATION, plain("platform-status", node_request()), image=OTHER, services=["drive_abci"]),
    # A node whose service is stopped: a fault of its own, unlike the two above.
    # On a resume that tells a member that is down from one not yet reached.
    "core-stopped": lambda: printed(OBSERVATION, plain("core-status"), running=False),
    "platform-stopped": lambda: printed(
        OBSERVATION, plain("platform-status", node_request()), services=["drive_abci"], running=False),
}


class RefusalContract(unittest.TestCase):
    def test_recorded_refusals_are_what_the_workers_print(self):
        # A line nobody proves would be a hand-written guess again.
        self.assertEqual(set(CASES), set(FIXTURE))
        for name, run in CASES.items():
            with self.subTest(name):
                self.assertEqual(run(), FIXTURE[name])


if __name__ == "__main__":
    unittest.main()
