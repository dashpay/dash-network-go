"""Retiring the images earlier upgrades left on a host: what goes, what stays,
and when the host refuses (no live hosts)."""
import copy
import hashlib
import itertools
from pathlib import Path
import tempfile
import unittest
from unittest import mock
import urllib.parse

import test_operation as fixture

w = fixture.w


def digest(text): return 'sha256:' + hashlib.sha256(text.encode()).hexdigest()


def pin(generation, component):
    """Images as a real fleet pins them: a repository and a digest."""
    return 'dashpay/' + component + '@' + digest(generation + component)


class Engine(fixture.Engine):
    """Adds Docker's image list and removal. Like Docker, it will not remove an
    image a container uses, and it can refuse one for a reason of its own."""
    def __init__(self):
        super().__init__(); self.refused = set(); self.removed = []; self.stalled = None

    def call(self, method, path, body=None, **kw):
        if path == '/images/json':
            self.calls.append((method, path))
            return [copy.deepcopy(i) for i in {i['Id']: i for i in self.images.values()}.values()]
        if method == 'DELETE' and path.startswith('/images/'):
            self.calls.append((method, path))
            image = urllib.parse.unquote(path[len('/images/'):])
            assert '?' not in image, 'forced or unpruned removal requested'
            if image == self.stalled: raise TimeoutError('the daemon does not answer')
            if image in self.refused or any(c['Image'] == image for c in self.containers.values()):
                raise w.Failure('docker-api-409')
            self.images = {k: v for k, v in self.images.items() if v['Id'] != image}
            self.removed.append(image)
            return [dict(Deleted=image)]
        return super().call(method, path, body, **kw)


def upgraded(root):
    """A validator whose reviewed upgrade of Drive, Tenderdash and DAPI is
    complete, with what earlier upgrades and other people left on its disk."""
    worker, engine, _ = fixture.host(root, pin)
    retiring = Engine()
    retiring.containers, retiring.images, retiring.originals = engine.containers, engine.images, engine.originals
    worker.engine = engine = retiring
    worker.apply()
    assert worker.read('operation.json')['phase'] == 'complete'

    def image(key, digests, tags=()):
        engine.images[key] = dict(Id=digest('image ' + key), Architecture='amd64', Os='linux', RepoDigests=list(digests), RepoTags=list(tags))
        return engine.images[key]['Id']
    left = dict(
        # Earlier versions of what this upgrade replaced: these are what fills the disk.
        drive_two_back=image('drive-2', ['dashpay/drive@' + digest('drive 2')]),
        drive_three_back=image('drive-3', ['dashpay/drive@' + digest('drive 3')], ['dashpay/drive:3.0.1']),
        tenderdash_two_back=image('tenderdash-2', ['dashpay/tenderdash@' + digest('tenderdash 2')]),
        # Docker says no to this one (for instance: two tags).
        dapi_refused=image('dapi-2', ['dashpay/dapi@' + digest('dapi 2')], ['dashpay/dapi:3.0.0', 'dashpay/dapi:3']),
        # Not this operation's: Core was not upgraded, and the rest is not ours at all.
        core_two_back=image('core-2', ['dashpay/core@' + digest('core 2')]),
        stranger=image('lego', ['goacme/lego@' + digest('lego')], ['goacme/lego:v4']),
        untagged=image('dangling', ['<none>@<none>'], ['<none>:<none>']),
        nameless=image('nameless', []),
        # A Drive image somebody also keeps under a name of their own.
        mirrored=image('drive-mirror', ['dashpay/drive@' + digest('drive mirror')], ['registry.example/keep/drive:pinned']),
        # One known only under a mirror, where the replaced Drive image is known too.
        mirror_only=image('drive-mirror-only', ['registry.example/mirror/drive@' + digest('drive mirror only')]),
        # Built or loaded on this host: a tag, no digest, and no registry to pull it from again.
        local=image('drive-local', [], ['dashpay/drive:debug']),
        # An old Drive image a stopped container of somebody else's still points at.
        held=image('drive-held', ['dashpay/drive@' + digest('drive held')]),
    )
    engine.refused.add(left['dapi_refused'])
    engine.images[pin('old', 'drive')]['RepoDigests'].append('registry.example/mirror/drive@' + pin('old', 'drive').split('@')[1])
    engine.containers['somebody-elses'] = dict(Id=hashlib.sha256(b'else').hexdigest(), Name='/somebody-elses', Image=left['held'], Config=dict(Image='dashpay/drive:old'),
                                              Mounts=[], State=dict(Running=False, StartedAt='then'), RestartCount=0, HostConfig=dict(NetworkMode='bridge'), NetworkSettings=dict(Networks={}))
    free = iter([10 * 2**30, 13 * 2**30])
    worker.free = lambda: next(free)
    return worker, engine, left


class RetireTest(unittest.TestCase):
    def test_a_completed_upgrade_removes_only_the_versions_before_the_one_it_replaced(self):
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, left = upgraded(Path(tmp))
            marker = worker.read('operation.json'); services = copy.deepcopy(engine.containers); count = len(engine.calls)
            result = worker.retire()
            self.assertEqual(sorted([left['drive_two_back'], left['drive_three_back'], left['tenderdash_two_back']]), sorted(engine.removed))
            self.assertEqual(dict(instanceId='i-00000001', retired=dict(images=3, left=1, freedBytes=3 * 2**30)), result)
            # What runs, what this upgrade replaced, and everything that is not this operation's.
            present = {i['Id'] for i in engine.images.values()}
            for component in ['drive', 'tenderdash', 'dapi']:
                self.assertIn(pin('new', component), present); self.assertIn(pin('old', component), present)
            self.assertIn(pin('old', 'core'), present)
            for kept in ['dapi_refused', 'core_two_back', 'stranger', 'untagged', 'nameless', 'mirrored', 'mirror_only', 'local', 'held']:
                self.assertIn(left[kept], present, kept)
            # No container was touched, and the host's record is as the upgrade left it.
            self.assertEqual(services, engine.containers)
            self.assertEqual(marker, worker.read('operation.json'))
            for method, path in engine.calls[count:]:
                self.assertTrue(method == 'GET' or (method == 'DELETE' and path.startswith('/images/')), (method, path))
            # Again: nothing left to remove but the one Docker refuses.
            worker.free = lambda: 0
            self.assertEqual(dict(images=0, left=1, freedBytes=0), worker.retire()['retired'])

    def test_a_plan_that_names_docker_hub_in_full_retires_the_same_images(self):
        """Docker lists a Docker Hub image without the registry; a plan may pin it with."""
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, left = upgraded(Path(tmp))
            full = {c: 'docker.io/' + p for c, p in worker.q['pins'].items()}
            for c, p in worker.q['pins'].items(): engine.images[full[c]] = engine.images[p]
            worker.atomic('operation.json', dict(worker.read('operation.json'), pins=full)); worker.q['pins'] = full
            self.assertEqual(dict(images=3, left=1, freedBytes=3 * 2**30), worker.retire()['retired'])
            self.assertEqual(sorted([left['drive_two_back'], left['drive_three_back'], left['tenderdash_two_back']]), sorted(engine.removed))

    def test_a_host_stops_after_a_minute_or_when_the_daemon_stops_answering(self):
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, left = upgraded(Path(tmp))
            # The clock is read once for the deadline and once before each removal.
            with mock.patch.object(w.time, 'monotonic', side_effect=itertools.chain([0, 0, 0], itertools.repeat(100))):
                self.assertEqual(dict(images=2, left=2), {k: v for k, v in worker.retire()['retired'].items() if k != 'freedBytes'})
            self.assertEqual(2, len(engine.removed))
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, left = upgraded(Path(tmp))
            engine.stalled = left['drive_three_back']
            result = worker.retire()['retired']
            self.assertEqual([left['drive_two_back']], engine.removed)
            self.assertEqual((1, 3), (result['images'], result['left']))
            # Nothing more was asked of a daemon that had stopped answering.
            self.assertEqual(2, sum(1 for method, _ in engine.calls if method == 'DELETE' and _.startswith('/images/')))

    def test_nothing_is_removed_unless_this_upgrade_is_complete_on_this_host(self):
        def refused(code, change):
            with tempfile.TemporaryDirectory() as tmp:
                worker, engine, _ = upgraded(Path(tmp))
                change(worker)
                with self.assertRaisesRegex(w.Failure, '^' + code + '$'): worker.retire()
                self.assertEqual([], engine.removed)

        def rewrite(**fields):
            def change(worker):
                worker.atomic('operation.json', dict(worker.read('operation.json'), **fields))
            return change
        refused('operation-not-complete', rewrite(phase='applying'))
        refused('operation-not-complete', rewrite(operation='deploy'))
        refused('operation-not-complete', rewrite(migration=dict(kind='legacy-testnet-v5')))
        refused('operation-not-complete', lambda worker: worker.q.update(operationId='b' * 64))
        refused('operation-not-complete', lambda worker: worker.q.update(pins=dict(worker.q['pins'], core=pin('new', 'core'))))
        refused('operation-not-complete', lambda worker: (worker.root / 'operation.json').unlink())
        refused('not-enrolled', lambda worker: worker.q.update(fleetId='another-fleet'))
        refused('migration-retired', lambda worker: worker.q.update(migration=dict(kind='legacy-testnet-v5')))

if __name__ == '__main__':
    unittest.main()
