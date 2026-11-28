import datetime
import fcntl
import http.server
import importlib.util
import json
import os
from pathlib import Path
import shutil
import socketserver
import stat
import subprocess
import socket
import ssl
import tempfile
import threading
import unittest
from unittest import mock


def load(name):
    p = Path(__file__).resolve().parents[1] / (name + '.py')
    spec = importlib.util.spec_from_file_location('seed_' + name, p)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


renew = load('renew')
worker = load('worker')


class CertificateTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.root = Path(cls.tmp.name)
        def openssl(*args):
            subprocess.run(['openssl', *args], cwd=cls.root, check=True, capture_output=True)
        # Python 3.13+ verifies with VERIFY_X509_STRICT by default, which rejects
        # a CA without keyUsage and a leaf without an authority key identifier.
        # Publicly trusted chains carry both; state them instead of relying on
        # what this OpenSSL CLI happens to add.
        openssl('req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-subj', '/CN=Test CA', '-days', '10', '-addext', 'keyUsage=critical,keyCertSign,cRLSign', '-keyout', 'ca.key', '-out', 'ca.crt')
        openssl('req', '-newkey', 'rsa:2048', '-nodes', '-subj', '/CN=seed.example.org', '-keyout', 'leaf.key', '-out', 'leaf.csr')
        (cls.root/'san').write_text('subjectAltName=DNS:seed.example.org,IP:8.8.8.8\nextendedKeyUsage=serverAuth\nbasicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\nauthorityKeyIdentifier=keyid:always\n')
        openssl('x509', '-req', '-in', 'leaf.csr', '-CA', 'ca.crt', '-CAkey', 'ca.key', '-CAcreateserial', '-days', '5', '-extfile', 'san', '-out', 'leaf.crt')
        (cls.root/'trust').mkdir()
        (cls.root/'trust/ca.crt').write_bytes((cls.root/'ca.crt').read_bytes())
        openssl('rehash', str(cls.root/'trust'))

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def test_real_chain_hostname_ip_and_key(self):
        cfg = {'hostname': 'seed.example.org', 'address': '8.8.8.8'}
        renew.verify_pair(self.root/'leaf.crt', self.root/'leaf.key', cfg, str(self.root/'trust'))
        for changed in [dict(cfg, hostname='other.example.org'), dict(cfg, address='8.8.4.4')]:
            with self.assertRaises(Exception):
                renew.verify_pair(self.root/'leaf.crt', self.root/'leaf.key', changed, str(self.root/'trust'))
        with self.assertRaises(renew.Failure):
            renew.verify_pair(self.root/'leaf.crt', self.root/'ca.key', cfg, str(self.root/'trust'))
        with self.assertRaises(renew.Failure):
            renew.verify_pair(self.root/'leaf.crt', self.root/'leaf.key', cfg)

    def test_real_served_tls_validates_both_identities(self):
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(str(self.root/'leaf.crt'), str(self.root/'leaf.key'))
        # renew.peer hangs up as soon as it has the certificate. A TLS 1.3 server
        # still has session tickets to send then and gets EPIPE (from recv on
        # the CI image), and this listener would close before the IP identity.
        context.num_tickets = 0
        listener = socket.socket()
        listener.bind(('127.0.0.1', 0))
        listener.listen(4)
        listener.settimeout(5)
        address = listener.getsockname()
        errors = []
        def server():
            try:
                for _ in range(2):
                    client, _ = listener.accept()
                    with context.wrap_socket(client, server_side=True) as tls:
                        tls.recv(1)
            except Exception as e:
                errors.append(e)
            finally:
                listener.close()
        thread = threading.Thread(target=server, daemon=True)
        thread.start()
        real_connect = socket.create_connection
        real_context = ssl.create_default_context
        def strict_context():
            # Strict on every interpreter, so the fixture cannot pass on an
            # older Python and fail on the next runner image.
            trusted = real_context(cafile=str(self.root/'ca.crt'))
            trusted.verify_flags |= ssl.VERIFY_X509_STRICT
            return trusted
        with mock.patch.object(renew.socket, 'create_connection', side_effect=lambda *_a, **_kw: real_connect(address, timeout=5)), mock.patch.object(renew.ssl, 'create_default_context', side_effect=strict_context):
            cfg = {'hostname': 'seed.example.org', 'address': '8.8.8.8'}
            renew.wait_peer(cfg, renew.leaf_der((self.root/'leaf.crt').read_bytes()))
        thread.join(6)
        self.assertFalse(thread.is_alive())
        self.assertEqual(errors, [])


class InstallationTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        for name, value in [('served.crt', b'old-cert'), ('served.key', b'old-key'), ('new.crt', b'new-cert'), ('new.key', b'new-key')]:
            (self.root/name).write_bytes(value)
        self.cfg = {'certificate': str(self.root/'served.crt'), 'key': str(self.root/'served.key'), 'gateway': 'gateway', 'hostname': 'seed.example.org', 'address': '8.8.8.8'}

    def test_success_preserves_bind_mount_inodes(self):
        inodes = [Path(self.cfg[x]).stat().st_ino for x in ['certificate', 'key']]
        with mock.patch.object(renew, 'verify_pair'), mock.patch.object(renew, 'reload') as reload, mock.patch.object(renew, 'wait_peer'), mock.patch.object(renew, 'leaf_der', side_effect=lambda x: x):
            renew.install(self.root, self.cfg, self.root/'new.crt', self.root/'new.key')
        self.assertEqual(inodes, [Path(self.cfg[x]).stat().st_ino for x in ['certificate', 'key']])
        self.assertEqual((self.root/'served.crt').read_bytes(), b'new-cert')
        self.assertFalse((self.root/'pending-install.json').exists())
        reload.assert_called_once()

    def test_failed_reload_restores_both_files(self):
        with mock.patch.object(renew, 'verify_pair'), mock.patch.object(renew, 'reload', side_effect=[renew.Failure('reload-failed'), None]), mock.patch.object(renew, 'wait_peer'), mock.patch.object(renew, 'leaf_der', side_effect=lambda x: x):
            with self.assertRaises(renew.Failure):
                renew.install(self.root, self.cfg, self.root/'new.crt', self.root/'new.key')
        self.assertEqual((self.root/'served.crt').read_bytes(), b'old-cert')
        self.assertEqual((self.root/'served.key').read_bytes(), b'old-key')

    def test_interrupted_pair_recovered_before_reissue(self):
        original = renew.write_existing
        def power_loss(path, data):
            if path == self.cfg['certificate']:
                raise KeyboardInterrupt()
            original(path, data)
        with mock.patch.object(renew, 'verify_pair'), mock.patch.object(renew, 'write_existing', side_effect=power_loss):
            with self.assertRaises(KeyboardInterrupt):
                renew.install(self.root, self.cfg, self.root/'new.crt', self.root/'new.key')
        self.assertTrue((self.root/'pending-install.json').exists())
        self.assertEqual((self.root/'served.key').read_bytes(), b'new-key')
        with mock.patch.object(renew, 'reload'), mock.patch.object(renew, 'wait_peer'), mock.patch.object(renew, 'leaf_der', side_effect=lambda x: x):
            renew.recover(self.root, self.cfg)
        self.assertEqual((self.root/'served.key').read_bytes(), b'old-key')
        self.assertEqual((self.root/'served.crt').read_bytes(), b'old-cert')

    def test_invalid_certificate_never_writes(self):
        with mock.patch.object(renew, 'verify_pair', side_effect=renew.Failure('invalid')), mock.patch.object(renew, 'write_existing') as write:
            with self.assertRaises(renew.Failure):
                renew.install(self.root, self.cfg, self.root/'new.crt', self.root/'new.key')
            write.assert_not_called()

    def test_recovery_rejects_tampered_backup(self):
        (self.root/'pending-install.json').write_text(json.dumps({'certificate': '/wrong', 'key': self.cfg['key']}))
        with self.assertRaisesRegex(renew.Failure, 'recovery-path-mismatch'):
            renew.recover(self.root, self.cfg)

    def test_symlink_not_followed(self):
        link = self.root/'link'; link.symlink_to(self.root/'served.key')
        with self.assertRaises(OSError):
            renew.write_existing(link, b'oops')
        self.assertEqual((self.root/'served.key').read_bytes(), b'old-key')


class PreservationTests(unittest.TestCase):
    def test_container_configuration_and_start_time_preserved(self):
        expected = {'containers': {'core': {'id': 'a', 'startedAt': 'before'}, 'helper': {'id': 'h'}}, 'files': {'/config': 'sha'}}
        current = {'containers': {'core': {'id': 'a', 'startedAt': 'before'}}, 'files': {'/config': 'sha'}}
        worker.assert_preserved(expected, current, 'helper')
        current['containers']['core']['startedAt'] = 'after'
        with self.assertRaisesRegex(worker.Failure, 'preserved-container-drift'):
            worker.assert_preserved(expected, current, 'helper')

    def test_drifted_config_rejected(self):
        expected = {'containers': {}, 'files': {'/config': 'old'}}
        with self.assertRaisesRegex(worker.Failure, 'preserved-configuration-drift'):
            worker.assert_preserved(expected, {'containers': {}, 'files': {'/config': 'new'}}, 'helper')


class PackageBackupTests(unittest.TestCase):
    """The rollback package, built as the worker runs: as umask 077."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.addCleanup(os.umask, os.umask(0o077))
        self.root = Path(self.tmp.name)/'operation'
        self.root.mkdir()
        # An installed package: its files, and the status record dpkg keeps.
        self.installed = Path(self.tmp.name)/'installed'
        for d in ['', 'usr', 'usr/bin', 'usr/lib', 'usr/lib/dashmate']:
            (self.installed/d).mkdir()
            (self.installed/d).chmod(0o755)
        (self.installed/'usr/lib/dashmate/run').write_text('#!/bin/sh\n')
        (self.installed/'usr/lib/dashmate/run').chmod(0o755)
        (self.installed/'usr/lib/dashmate/data.json').write_text('{}\n')
        (self.installed/'usr/lib/dashmate/data.json').chmod(0o644)
        (self.installed/'usr/bin/dashmate').symlink_to('../lib/dashmate/run')
        # As `dpkg-query -L` prints it: every directory down from the root.
        self.listing = '/.\n' + ''.join(str(p) + '\n' for p in [*reversed(self.installed.parents[:-1]), self.installed, *sorted(self.installed.rglob('*'))])
        self.status = ('Package: dashmate\nStatus: install ok installed\nPriority: optional\nSection: default\nInstalled-Size: 1\n'
                       'Maintainer: Dash <ops@example.org>\nArchitecture: all\nVersion: 1.8.0\nConfig-Version: 1.8.0\nDescription: Dashmate\n distribution package\n')

    def queries(self, real):
        def run(args, timeout=60, data=None):
            if args[0] == 'dpkg-query':
                return (self.status if args[1] == '-s' else self.listing).encode()
            return real(args, timeout, data)
        return mock.patch.object(worker, 'run', side_effect=run)

    def fake_dpkg_deb(self, seen, corrupt=False):
        # dpkg-deb's own rule for the control directory, for hosts without dpkg.
        def run(args, timeout=60, data=None):
            if args[1] == '--build':
                stage, out = Path(args[-2]), Path(args[-1])
                seen['control'] = (stage/'DEBIAN').stat().st_mode & 0o7777
                seen['fields'] = (stage/'DEBIAN/control').read_text()
                seen['files'] = sorted(str(p.relative_to(stage)) for p in stage.rglob('*'))
                worker.require(0o755 <= seen['control'] <= 0o775, 'command-failed')
                out.write_bytes(b'archive')
            else:
                worker.require(not corrupt and Path(args[-1]).read_bytes() == b'archive', 'command-failed')
            return b''
        return run

    def test_control_directory_is_buildable_whatever_the_umask(self):
        seen = {}
        with self.queries(self.fake_dpkg_deb(seen)):
            worker.backup_package(self.root)
        self.assertEqual(seen['control'], 0o755)
        self.assertNotIn('Status:', seen['fields'])
        self.assertNotIn('Config-Version:', seen['fields'])
        self.assertIn('Description: Dashmate\n distribution package\n', seen['fields'])
        self.assertEqual((self.root/'dashmate-rollback.deb').read_bytes(), b'archive')
        self.assertEqual(sorted(p.name for p in self.root.iterdir()), ['dashmate-rollback.deb'])

    def test_archive_of_an_interrupted_run_is_never_trusted(self):
        (self.root/'dashmate-rollback.deb').write_bytes(b'half an arch')
        (self.root/'package-stage/DEBIAN').mkdir(parents=True)
        (self.root/'package-stage/left-behind').write_text('stale')
        seen = {}
        with self.queries(self.fake_dpkg_deb(seen)):
            worker.backup_package(self.root)
        self.assertEqual((self.root/'dashmate-rollback.deb').read_bytes(), b'archive')
        self.assertNotIn('left-behind', seen['files'])

    def test_archive_that_cannot_be_read_back_is_not_published(self):
        (self.root/'dashmate-rollback.deb').write_bytes(b'half an arch')
        with self.queries(self.fake_dpkg_deb({}, corrupt=True)), self.assertRaisesRegex(worker.Failure, 'command-failed'):
            worker.backup_package(self.root)
        self.assertFalse((self.root/'dashmate-rollback.deb').exists())

    @unittest.skipUnless(shutil.which('dpkg-deb'), 'needs the real dpkg-deb (present on the CI runners)')
    def test_real_dpkg_deb_builds_a_reinstallable_package(self):
        (self.root/'dashmate-rollback.deb').write_bytes(b'half an arch')
        with self.queries(worker.run):
            worker.backup_package(self.root)
        archive = str(self.root/'dashmate-rollback.deb')
        def deb(action, *fields):
            return subprocess.run(['dpkg-deb', action, archive, *fields], check=True, capture_output=True, text=True).stdout
        deb('--info')
        self.assertEqual(deb('--field', 'Package', 'Version').split(), ['Package:', 'dashmate', 'Version:', '1.8.0'])
        # dpkg --install refuses a control file that carries database fields.
        self.assertEqual(deb('--field', 'Status').strip(), '')
        contents = {line.split()[5]: line for line in deb('--contents').splitlines()}
        inside = '.' + str(self.installed)
        self.assertTrue(contents['./'].startswith('d' + stat_mode(Path('/'))), contents['./'])
        self.assertTrue(contents[inside + '/usr/lib/dashmate/'].startswith('drwxr-xr-x'))
        self.assertTrue(contents[inside + '/usr/lib/dashmate/run'].startswith('-rwxr-xr-x'))
        self.assertTrue(contents[inside + '/usr/lib/dashmate/data.json'].startswith('-rw-r--r--'))
        self.assertTrue(contents[inside + '/usr/bin/dashmate'].endswith('-> ../lib/dashmate/run'))
        self.assertEqual(sorted(p.name for p in self.root.iterdir()), ['dashmate-rollback.deb'])


def stat_mode(path):
    return stat.filemode(path.stat().st_mode)[1:]


def helper(**changes):
    saved = {'Name': '/helper', 'Id': 'original', 'Image': 'sha256:image', 'Created': '2026-11-01T10:00:00.123456789Z', 'State': {'Running': True},
             'Config': {'Image': 'dashpay/dashmate-helper:1', 'Hostname': 'helper', 'Labels': {'com.docker.compose.service': 'dashmate_helper'}},
             'HostConfig': {'RestartPolicy': {'Name': 'on-failure', 'MaximumRetryCount': 3}, 'NetworkMode': 'seed',
                            'Binds': ['/home/dashmate/.dashmate:/home/dashmate/.dashmate', '/var/run/docker.sock:/var/run/docker.sock']},
             'Mounts': [{'Type': 'bind', 'Source': '/home/dashmate/.dashmate', 'Destination': '/home/dashmate/.dashmate', 'Mode': '', 'RW': True},
                        {'Type': 'bind', 'Source': '/var/run/docker.sock', 'Destination': '/var/run/docker.sock', 'Mode': '', 'RW': True},
                        {'Type': 'volume', 'Name': 'a1' * 32, 'Source': '/var/lib/docker/volumes/' + 'a1' * 32 + '/_data', 'Destination': '/tmp/cache', 'RW': True}],
             'NetworkSettings': {'Networks': {'seed': {'Aliases': ['helper'], 'Links': None, 'IPAMConfig': None, 'Gateway': '172.18.0.1'}}}}
    return dict(saved, **changes)


# When a rollback journaled that it was about to recreate the helper.
INTENT = int(datetime.datetime(2026, 11, 28, 21, 0, 0, tzinfo=datetime.timezone.utc).timestamp())


def recreated(**changes):
    """The copy restore_helper created, as a daemon reports it: a new ID and
    creation time, the image recorded as the create named it (by ID, where the
    original was created by reference), mounts listed in another order, and an
    anonymous volume under a name Docker made up anew."""
    saved = helper()
    copy = dict(saved, Id='recreated', Created='2026-11-28T21:00:02.987654321Z', Config=dict(saved['Config'], Image=saved['Image']),
                Mounts=[dict(saved['Mounts'][2], Name='b2' * 32, Source='/var/lib/docker/volumes/' + 'b2' * 32 + '/_data'), saved['Mounts'][1], saved['Mounts'][0]])
    return dict(copy, **changes)


class HelperRestoreTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.journal = self.root/'helper-restored.json'

    def restore(self, present, run=None, created='recreated'):
        calls = []
        def record(args, timeout=60, data=None):
            calls.append(args)
            if run:
                run(args)
            return b''
        with mock.patch.object(worker, 'containers', return_value=present), mock.patch.object(worker, 'run', side_effect=record), mock.patch.object(worker, 'docker_create', return_value=created) as create:
            worker.restore_helper(helper(), self.root)
        return calls, create

    def test_retry_after_the_helper_was_recreated(self):
        def start_fails(args):
            worker.require(args[:2] != ['docker', 'start'], 'command-failed')
        with self.assertRaises(worker.Failure):
            self.restore([], run=start_fails)
        # The first attempt recreated the helper: it has a new ID now, and
        # Docker reports the definition it was given with its own additions.
        # Its ID was written down, so it is known by that alone.
        calls, create = self.restore([recreated(Config=dict(recreated()['Config'], Domainname=''))])
        create.assert_not_called()
        self.assertEqual(calls, [['docker', 'update', '--restart=on-failure:3', 'helper'], ['docker', 'start', 'helper']])
        self.assertEqual(json.loads(self.journal.read_text()), {'id': 'recreated'})

    def test_helper_of_a_create_that_died_before_its_record_is_taken_up(self):
        # The attempt journaled its intent, created the helper and died before
        # it could write the new ID down.
        self.journal.write_text(json.dumps({'creating': True, 'at': INTENT}))
        calls, create = self.restore([recreated()])
        create.assert_not_called()
        self.assertEqual(calls, [['docker', 'update', '--restart=on-failure:3', 'helper'], ['docker', 'start', 'helper']])
        self.assertEqual(json.loads(self.journal.read_text()), {'id': 'recreated'})

    def test_unknown_helper_without_a_journaled_create_is_refused(self):
        # No create of ours was in flight: whoever made it, it is not ours,
        # whether Docker reports its image by ID or by the original reference.
        for other in [recreated(), recreated(Config=helper()['Config'])]:
            with self.assertRaisesRegex(worker.Failure, 'helper-replaced-externally'):
                self.restore([other])
            self.assertFalse(self.journal.exists())

    def test_journaled_create_does_not_cover_a_different_container(self):
        saved = helper()
        host = saved['HostConfig']
        different = {
            'another bind': dict(HostConfig=dict(host, Binds=host['Binds'][:1] + ['/:/host'])),
            'a bind left out': dict(HostConfig=dict(host, Binds=host['Binds'][:1])),
            'another restart policy': dict(HostConfig=dict(host, RestartPolicy={'Name': 'always', 'MaximumRetryCount': 0})),
            'another network mode': dict(HostConfig=dict(host, NetworkMode='host')),
            'another network': dict(NetworkSettings={'Networks': {'elsewhere': {}}}),
            'a mount elsewhere': dict(Mounts=[dict(saved['Mounts'][0], Source='/etc')] + saved['Mounts'][1:]),
            'a read-only mount': dict(Mounts=[dict(saved['Mounts'][0], RW=False)] + saved['Mounts'][1:]),
            'older than the intent': dict(Created='2026-11-28T20:59:59.999999999Z'),
            'a creation time nobody can read': dict(Created='yesterday'),
            'another image': dict(Image='sha256:other'),
            'another command': dict(Config=dict(saved['Config'], Cmd=['sh'])),
        }
        for name, change in different.items():
            # Reported by reference too: a fault in the image comparison alone
            # must not be what refuses these.
            for config in [{}, dict(Config=saved['Config'])]:
                with self.subTest(name, byReference=bool(config)):
                    self.journal.write_text(json.dumps({'creating': True, 'at': INTENT}))
                    with self.assertRaisesRegex(worker.Failure, 'helper-replaced-externally'):
                        self.restore([recreated(**dict(config, **change))])
                    self.assertEqual(json.loads(self.journal.read_text()), {'creating': True, 'at': INTENT})

    def test_another_container_under_the_helper_name_is_refused(self):
        for other in [helper(Id='other', Image='sha256:other'), helper(Id='other', Config={'Image': 'something/else'})]:
            with self.assertRaisesRegex(worker.Failure, 'helper-replaced-externally'):
                self.restore([other])

    def test_recreated_from_the_saved_definition_by_the_api_the_daemon_runs(self):
        seen, journal, before = {}, self.journal, int(datetime.datetime.now(datetime.timezone.utc).timestamp())
        class Daemon(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                # What a retry would find had the worker died right here.
                seen.update(intent=json.loads(journal.read_text()) if journal.exists() else None)
                seen.update(path=self.path, body=json.loads(self.rfile.read(int(self.headers['Content-Length']))))
                answer = b'{"Id":"recreated","Warnings":[]}'
                self.send_response(201); self.send_header('Content-Length', str(len(answer))); self.end_headers()
                self.wfile.write(answer)
            def log_message(self, *_):
                pass
        with socketserver.UnixStreamServer(str(self.root/'docker.sock'), Daemon) as daemon:
            thread = threading.Thread(target=daemon.handle_request, daemon=True)
            thread.start()
            with mock.patch.object(worker, 'DOCKER_SOCKET', str(self.root/'docker.sock')), mock.patch.object(worker, 'containers', return_value=[]), mock.patch.object(worker, 'run', return_value=b''):
                worker.restore_helper(helper(), self.root)
            thread.join(5)
        # Any version prefix is one that some Docker Engine refuses.
        self.assertEqual(seen['path'], '/containers/create?name=helper')
        self.assertEqual(seen['body']['Image'], 'sha256:image')
        self.assertEqual(seen['body']['HostConfig'], helper()['HostConfig'])
        self.assertEqual(seen['body']['NetworkingConfig'], {'EndpointsConfig': {'seed': {'Aliases': ['helper']}}})
        # The intent is on disk before the daemon is asked, the new ID after.
        self.assertIsNotNone(seen['intent'], 'nothing journaled before the create')
        self.assertIs(seen['intent'].get('creating'), True)
        self.assertGreaterEqual(seen['intent']['at'], before)
        self.assertEqual(json.loads(self.journal.read_text()), {'id': 'recreated'})


class AbandonTests(unittest.TestCase):
    """A failed adoption puts the original pair back while its renewal may still run."""

    SOURCE = ('from pathlib import Path\n'
              'def recover(root, config): pass\n'
              'def write_existing(path, data): Path(path).write_bytes(data)\n'
              'def reload(config): Path(config["reloaded"]).touch()\n')

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        for name, value in [('served.crt', b'staging-cert'), ('served.key', b'staging-key'), ('original-certificate', b'old-cert'), ('original-key', b'old-key')]:
            (self.root/name).write_bytes(value)
        self.config = {'certificate': str(self.root/'served.crt'), 'key': str(self.root/'served.key'), 'reloaded': str(self.root/'reloaded')}
        self.q = {'target': {'name': 'seed-1', 'helper': 'helper'}, 'plan': {'acmeImage': 'lego@sha256:1'}, 'renewSource': self.SOURCE}
        # The renewal service, started by the adoption and still running.
        self.service = open(self.root/'renew.lock', 'a')
        self.addCleanup(self.service.close)
        fcntl.flock(self.service, fcntl.LOCK_EX)
        self.calls = []
        # The unit files the adoption wrote before it changed anything.
        self.units = self.root/'units'
        self.units.mkdir()
        for ext in ['service', 'timer']:
            (self.units/('dashnet-seed-1-tls.' + ext)).write_text('[Unit]\n')
        units = mock.patch.object(worker, 'UNITS', self.units, create=True)
        units.start()
        self.addCleanup(units.stop)

    def host(self, stop=0, disable=5):
        def run(args, **_):
            self.calls.append(args)
            code = 0
            if args[:2] == ['systemctl', 'disable']:
                code = disable  # A timer systemd never loaded.
                if not (self.units/args[-1]).exists():
                    code = 1  # systemd: "Unit file ... does not exist."
            if args[:2] == ['systemctl', 'stop']:
                code = stop
                if code == 0:
                    fcntl.flock(self.service, fcntl.LOCK_UN)
            return subprocess.CompletedProcess(args, code, b'', b'')
        return mock.patch.object(worker.subprocess, 'run', side_effect=run)

    def test_timer_whose_unit_file_is_gone_is_stopped_not_disabled(self):
        (self.units/'dashnet-seed-1-tls.timer').unlink()
        with self.host(), mock.patch.object(worker, 'containers', return_value=[]):
            worker.quiesce(self.q['target'], self.q['plan'])
        # Nothing to disable, but whatever systemd still holds of it is stopped.
        self.assertEqual(self.calls, [['systemctl', 'daemon-reload'], ['systemctl', 'stop', 'dashnet-seed-1-tls.timer'], ['systemctl', 'stop', 'dashnet-seed-1-tls.service']])

    def test_timer_that_cannot_be_disabled_ends_the_restore(self):
        # The file is there: exit 1 is a failure, not a missing unit.
        with self.host(disable=1), mock.patch.object(worker, 'containers', return_value=[]), self.assertRaisesRegex(worker.Failure, 'command-failed'):
            worker.quiesce(self.q['target'], self.q['plan'])
        self.assertNotIn(['systemctl', 'stop', 'dashnet-seed-1-tls.service'], self.calls)

    def test_running_renewal_is_stopped_before_its_lock_is_taken(self):
        with self.host():
            worker.abandon(self.q, self.root, self.config, helper())
        self.assertEqual((self.root/'served.crt').read_bytes(), b'old-cert')
        self.assertEqual((self.root/'served.key').read_bytes(), b'old-key')
        self.assertTrue((self.root/'reloaded').exists())
        self.assertLess(self.calls.index(['systemctl', 'daemon-reload']), self.calls.index(['systemctl', 'stop', 'dashnet-seed-1-tls.service']))
        # The whole restart policy: "on-failure" alone means retry for ever.
        self.assertEqual(self.calls[-2:], [['docker', 'update', '--restart=on-failure:3', 'helper'], ['docker', 'start', 'helper']])

    def test_lock_held_by_a_renewal_is_not_waited_for(self):
        # What the adoption's failure path met before it stopped the service.
        with self.host(), self.assertRaises(BlockingIOError):
            worker.restore_original(self.root, self.config, self.SOURCE)
        self.assertEqual((self.root/'served.crt').read_bytes(), b'staging-cert')

    def test_service_that_does_not_stop_ends_the_restore(self):
        with self.host(stop=1), self.assertRaisesRegex(worker.Failure, 'command-failed'):
            worker.abandon(self.q, self.root, self.config, helper())
        self.assertEqual((self.root/'served.crt').read_bytes(), b'staging-cert')

    def test_foreign_acme_container_is_not_stopped(self):
        foreign = [{'Name': '/dashnet-seed-1-acme', 'Config': {'Image': 'someone/else'}}]
        with self.host(), mock.patch.object(worker, 'containers', return_value=foreign), self.assertRaisesRegex(worker.Failure, 'acme-container-ownership-mismatch'):
            worker.quiesce(self.q['target'], self.q['plan'])
        self.assertNotIn(['docker', 'stop', '--time', '20', 'dashnet-seed-1-acme'], self.calls)


if __name__ == '__main__':
    unittest.main()
