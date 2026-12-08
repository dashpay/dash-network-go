"""The host's operation record: replay of an interrupted image replacement, and
what a record left by the retired legacy testnet v5 migration does (no live hosts)."""
import base64
import copy
import hashlib
import importlib.util
import urllib.parse
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('worker', Path(__file__).parents[1] / 'worker.py')
w = importlib.util.module_from_spec(spec)
spec.loader.exec_module(w)


class Engine:
    """Docker's API as the worker uses it: containers keep their mounts and
    environment across a remove and create, and a response can be lost."""
    def __init__(self):
        self.containers = {}; self.images = {}; self.serial = 0; self.calls = []; self.fail = None; self.originals = {}

    def image(self, name): return self.images.get(name)

    def inspect(self, name):
        return next((copy.deepcopy(c) for c in self.containers.values() if name in [c['Id'], c['Name'].lstrip('/')]), None)

    def call(self, method, path, body=None, **kw):
        self.calls.append((method, path))
        if path == '/containers/json?all=1': return [dict(Id=c['Id']) for c in self.containers.values()]
        if path.startswith('/containers/create?'):
            name = urllib.parse.parse_qs(urllib.parse.urlparse(path).query)['name'][0]
            old = next(c for c in self.originals.values() if c['Name'] == '/' + name)
            self.serial += 1
            c = copy.deepcopy(old); c['Id'] = hashlib.sha256(str(self.serial).encode()).hexdigest()
            c['Config'] = {k: v for k, v in body.items() if k not in ['HostConfig', 'NetworkingConfig']}
            c['HostConfig'] = copy.deepcopy(body['HostConfig'])
            c['Image'] = self.image(c['Config']['Image'])['Id']
            c['State'] = dict(Running=False, StartedAt='new')
            self.containers[name] = c
            if self.fail == 'create': self.fail = None; raise w.Failure('lost-create-response')
            return dict(Id=c['Id'])
        name = urllib.parse.urlparse(path).path.split('/')[2]; c = self.inspect(name)
        if method == 'DELETE':
            assert path.endswith('?v=false'), 'data deletion requested'
            del self.containers[c['Name'].lstrip('/')]
            return None
        c = self.containers[c['Name'].lstrip('/')]
        if '/stop?' in path: c['State']['Running'] = False
        elif path.endswith('/start'):
            c['State']['Running'] = True; c['State']['StartedAt'] = 'new'
            if self.fail == 'start': self.fail = None; raise w.Failure('lost-start-response')
        else: raise AssertionError(path)


def host(root, pin=lambda generation, component: generation + '-' + component):
    """An enrolled validator with Core, Drive, Tenderdash and DAPI, and a
    reviewed plan that replaces the three Platform images. `pin` names the
    image of a generation ('old' runs, 'new' is the plan's) of a component."""
    core = root / 'dash.conf'
    core.write_bytes(b'rpcwhitelist=drive_consensus:keep\n[test]\nport=19999\n')
    td = root / 'config.toml'
    td.write_bytes(b'[consensus]\ntimeout-commit="1s"\n')
    identity = root / 'node.key'
    identity.write_bytes(b'private-test-only')
    selected = {
        'core': dict(Mounts=[dict(Type='bind', Source=str(core), Destination='/dash/dash.conf')]),
        'tenderdash': dict(Mounts=[dict(Type='bind', Source=str(td), Destination='/td/config.toml'), dict(Type='bind', Source=str(identity), Destination='/td/node.key')]),
        'drive': dict(Config=dict(Env=['CORE_CONSENSUS_JSON_RPC_USERNAME=drive_consensus']), Mounts=[]),
        'dapi': dict(Mounts=[]),
    }
    q = dict(fleet=dict(metadata=dict(name='testnet'), chainType='testnet'), fleetId='fixture', operation='upgrade', operationId='a' * 64,
             target=dict(containers={k: k for k in selected}, instanceId='i-00000001', architecture='amd64'),
             pins={c: pin('new', c) for c in ['drive', 'tenderdash', 'dapi']})
    worker = w.Worker(q, root=root / 'journal')
    engine = Engine()
    for component, c in selected.items():
        for m in c['Mounts']: m.update(RW=False, Mode='ro')
        # Realized database volume and its name must survive every create.
        c['Mounts'].append(dict(Type='volume', Name=component + '-existing-data', Destination='/data', RW=True, Mode=''))
        c.update(Id=hashlib.sha256(component.encode()).hexdigest(), Name='/' + component, Image=pin('old', component),
                 State=dict(Running=True, StartedAt='old'), RestartCount=0, HostConfig=dict(NetworkMode='host'), NetworkSettings=dict(Networks={}))
        c.setdefault('Config', {}).update(Image=pin('old', component))
        for generation in ['old', 'new']:
            name = pin(generation, component)
            engine.images[name] = dict(Id=name, Architecture='amd64', Os='linux', RepoDigests=[name])
        engine.containers[component] = copy.deepcopy(c)
    engine.originals = copy.deepcopy(engine.containers)
    worker.engine = engine
    worker.health = lambda selected: ({}, [])
    worker.native_processes = lambda: {}
    worker.wait_abci = lambda: None
    before = worker.observe(); worker.q['expected'] = before
    worker.enroll()
    return worker, engine, dict(core=core, tenderdash=td, identity=identity)


def migrated(worker, files, phase):
    """The record the retired migration left on a validator: its two rewritten
    files, byte for byte, and the baseline of before it."""
    records = {}
    for name in ['core', 'tenderdash']:
        data = files[name].read_bytes()
        records[str(files[name])] = dict(before=base64.b64encode(b'before ' + data).decode(), after=base64.b64encode(data).decode(),
                                         digest='f' * 64, uid=0, gid=0, mode=0o644)
    baseline = dict(worker.q['expected'], filesHash='e' * 64)
    marker = dict(id='c' * 64, pins=dict(core='old-core', drive='old-drive', tenderdash='old-tenderdash', dapi='old-dapi'), baseline=baseline,
                  recipes={}, operation='upgrade', completed={}, phase=phase, drain=True,
                  migration=dict(kind='legacy-testnet-v5', epochStart='2026-10-15T00:00:00Z'), migrationPhase='installed', migrationFiles=records)
    worker.atomic('operation.json', marker)
    return marker


class OperationTest(unittest.TestCase):
    def test_apply_replays_lost_create_and_start_without_wiping_or_downgrading(self):
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, files = host(Path(tmp))
            before = worker.q['expected']
            engine.fail = 'create'
            with self.assertRaisesRegex(w.Failure, 'lost-create-response'): worker.apply()
            self.assertEqual('applying', worker.read('operation.json')['phase'])
            core_id = engine.inspect('core')['Id']
            engine.fail = 'start'
            with self.assertRaisesRegex(w.Failure, 'lost-start-response'): worker.apply()
            result = worker.apply()
            self.assertEqual(core_id, engine.inspect('core')['Id'])
            marker = worker.read('operation.json')
            self.assertEqual('complete', marker['phase'])
            self.assertEqual({'id', 'pins', 'baseline', 'recipes', 'operation', 'completed', 'phase', 'drain', 'dependency'}, set(marker))
            self.assertEqual(before['filesHash'], result['filesHash'])
            self.assertNotIn('migration', result)
            for component, c in engine.containers.items():
                self.assertEqual(engine.originals[component]['Mounts'], c['Mounts'])
                self.assertEqual(engine.originals[component]['Config'].get('Env'), c['Config'].get('Env'))
                self.assertTrue(c['State']['Running'])
                self.assertEqual(('old-' if component == 'core' else 'new-') + component, c['Image'])
            self.assertEqual(b'private-test-only', files['identity'].read_bytes())
            count = len(engine.calls)
            worker.apply()
            self.assertFalse(any(method != 'GET' for method, _ in engine.calls[count:]), 'completed replay mutated services')

    def test_a_finished_migration_record_is_history(self):
        """Dashmate re-salts Core's rpcauth on any command, and files are edited
        on purpose. The record of a migration that finished weeks ago compared
        its two files byte for byte in every observation, for ever."""
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, files = host(Path(tmp))
            migrated(worker, files, 'complete')
            files['core'].write_bytes(files['core'].read_bytes() + b'rpcauth=resalted\n')
            observed = worker.observe()
            self.assertNotIn('migration', observed)
            # The plan that follows is made from that observation, as any plan is.
            worker.q['expected'] = observed
            result = worker.apply()
            marker = worker.read('operation.json')
            self.assertEqual(('a' * 64, 'complete'), (marker['id'], marker['phase']))
            self.assertFalse({'migration', 'migrationPhase', 'migrationFiles'} & set(marker))
            self.assertEqual(observed['filesHash'], result['filesHash'])
            self.assertEqual('new-drive', engine.inspect('drive')['Image'])

    def test_an_unfinished_migration_record_refuses_by_name_and_stops_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, files = host(Path(tmp))
            migrated(worker, files, 'applying')
            self.assertNotIn('migration', worker.observe())
            count = len(engine.calls)
            with self.assertRaisesRegex(w.Failure, '^unfinished-retired-migration$'): worker.apply()
            self.assertFalse(any(method != 'GET' for method, _ in engine.calls[count:]))
            self.assertEqual('c' * 64, worker.read('operation.json')['id'])

    def test_only_the_miner_lease_may_still_carry_the_migration_name(self):
        with tempfile.TemporaryDirectory() as tmp:
            worker, engine, files = host(Path(tmp))
            worker.q['migration'] = dict(kind='legacy-testnet-v5', epochStart='2026-10-15T00:00:00Z')
            count = len(engine.calls)
            for action in [worker.stage, worker.apply]:
                with self.assertRaisesRegex(w.Failure, '^migration-retired$'): action()
            self.assertFalse(any(method != 'GET' for method, _ in engine.calls[count:]))
            self.assertIsNone(worker.read('operation.json'))
            worker.q['action'] = 'admit'
            with self.assertRaisesRegex(w.Failure, '^action-refused$'): worker.execute()


if __name__ == '__main__': unittest.main()
