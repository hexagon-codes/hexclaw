#!/usr/bin/env python3
"""显式运行的隔离 Docker 运维回归；不连接云端、现存项目或真实模型。"""

import fcntl
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest
from unittest import mock
import uuid

ROOT = Path(__file__).resolve().parents[1]


def command(*args, env=None, check=True, timeout=120):
    result = subprocess.run([str(a) for a in args], capture_output=True, env=env, timeout=timeout)
    if check and result.returncode:
        raise AssertionError(f'{args[0]} failed ({result.returncode}): {result.stderr.decode()}')
    return result


def docker_json(*args):
    return json.loads(command('docker', *args).stdout)


def wait_for(predicate, timeout=30):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = predicate()
        if value:
            return value
        time.sleep(.1)
    raise AssertionError('Condition did not become ready')


class DockerOperations(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.temporary = tempfile.TemporaryDirectory(prefix='hexclaw-ops-')
        cls.root = Path(cls.temporary.name)
        cls.prefix = 'hexclaw-ops-' + uuid.uuid4().hex[:10]
        cls.registry = cls.prefix + '-registry'
        cls.tags = []
        cls.images = {}
        cls.projects = []
        cls.volumes = []
        cls.addClassCleanup(cls.cleanup)
        command('docker', 'version', '--format', '{{.Server.Version}}')
        command('docker', 'run', '-d', '--name', cls.registry, '-p', '127.0.0.1::5000', 'registry:2')
        port = docker_json('inspect', cls.registry)[0]['NetworkSettings']['Ports']['5000/tcp'][0]['HostPort']
        cls.repository = f'127.0.0.1:{port}/{cls.prefix}'
        git = cls.root / 'repository'
        command('git', 'init', '--bare', git)
        env = dict(os.environ, GIT_AUTHOR_NAME='HexClaw test', GIT_COMMITTER_NAME='HexClaw test',
                   GIT_AUTHOR_EMAIL='test@example.invalid', GIT_COMMITTER_EMAIL='test@example.invalid')
        tree = subprocess.run(['git', '-C', str(git), 'mktree'], input=b'', capture_output=True, check=True).stdout.decode().strip()
        cls.first = command('git', '-C', git, 'commit-tree', tree, '-m', 'baseline', env=env).stdout.decode().strip()
        cls.next = command('git', '-C', git, 'commit-tree', tree, '-p', cls.first, '-m', 'candidate', env=env).stdout.decode().strip()
        cls.git = git
        command('git', '-C', git, 'update-ref', 'refs/heads/deploy', cls.next)
        build = cls.root / 'build'
        cls.build = build
        build.mkdir()
        shutil.copyfile(Path(__file__).with_name('fixture_service.py'), build / 'service.py')
        (build / 'Dockerfile').write_text('''FROM python:3.13-alpine
RUN pip install --no-cache-dir PyYAML==6.0.3
ARG REVISION
ARG CRASH=0
ARG ARCHIVE_FAIL=0
ARG FIXTURE_VARIANT=common
LABEL org.opencontainers.image.revision=$REVISION
LABEL fixture.variant=$FIXTURE_VARIANT
ENV HOME=/data FIXTURE_CRASH=$CRASH
COPY service.py /service.py
RUN if [ "$ARCHIVE_FAIL" = "1" ]; then mv /bin/tar /bin/real-tar; printf '#!/bin/sh\\nexit 42\\n' > /bin/tar; chmod +x /bin/tar; fi
ENTRYPOINT ["python3", "/service.py"]
CMD ["--config", "/data/.hexclaw/hexclaw.yaml"]
''')
        for name, revision, crash, fail in [('old', cls.first, '0', '0'), ('next', cls.next, '0', '0'),
                                             ('crash', cls.next, '1', '0'), ('archive-fail', cls.first, '0', '1')]:
            tag = cls.repository + ':' + name
            cls.tags.append(tag)
            command('docker', 'build', '--quiet', '--tag', tag, '--build-arg', 'REVISION=' + revision,
                    '--build-arg', 'CRASH=' + crash, '--build-arg', 'ARCHIVE_FAIL=' + fail, build, timeout=180)
            command('docker', 'push', tag)
            image = docker_json('image', 'inspect', tag)[0]
            cls.images[name] = {'id': image['Id'], 'digest': image['RepoDigests'][0]}

    @classmethod
    def cleanup(cls):
        for project in cls.projects:
            command('docker', 'compose', '--project-directory', project, 'down', '--volumes', '--remove-orphans', check=False)
        for volume in cls.volumes:
            command('docker', 'volume', 'rm', volume, check=False)
        command('docker', 'rm', '-f', cls.registry, check=False)
        for tag in cls.tags:
            command('docker', 'image', 'rm', tag, check=False)
        for image in cls.images.values():
            command('docker', 'image', 'rm', image['digest'], check=False)
        cls.temporary.cleanup()

    def setUp(self):
        command('git', '-C', self.git, 'update-ref', 'refs/heads/deploy', self.next)
        self.project = self.root / self._testMethodName
        self.project.mkdir()
        self.projects.append(self.project)
        self.name = self.prefix + '-' + str(len(self.projects))
        self.volume = self.name + '-data'
        self.volumes.append(self.volume)
        self.settings = self.project / 'target.json'
        self.settings.write_text(json.dumps({'repository': str(self.git), 'ref': 'refs/heads/deploy',
                                             'compose_files': ['compose.yaml'], 'project_name': self.name}))
        self.compose = ['docker', 'compose', '--project-directory', str(self.project)]

    def start(self, image='old'):
        configuration = {'name': self.name, 'services': {'hexclaw': {
            'image': '${HEXCLAW_IMAGE:-' + self.images[image]['digest'] + '}',
            'volumes': ['data:/data'], 'stop_grace_period': '10s'}},
            'volumes': {'data': {'name': self.volume}}}
        (self.project / 'compose.yaml').write_text(json.dumps(configuration))
        command('docker', 'volume', 'create', self.volume)
        seed = """from pathlib import Path
import json
p=Path('/data/.hexclaw');p.mkdir(exist_ok=True)
(p/'hexclaw.yaml').write_text(json.dumps({'server':{'port':16060,'api_token':'fixture-only'},'storage':{'sqlite':{'path':str(p/'data.db')}},'llm':{'provider':'fixture-provider','model':'fixture-model','api_key':'fixture-only-key'},'observe':{'log_retention_days':15}}))
for name,content in [('objects/original.txt','original attachment'),('memory/entries.json','[{"id":"memory-1","content":"original memory"}]'),('memory/events.json','{"event-1":"applied"}'),('master.key','fixture-master-key'),('logs/hexclaw.log','existing application log'),('knowledge/original.txt','existing knowledge content')]:
 f=p/name;f.parent.mkdir(exist_ok=True);f.write_text(content)
"""
        command('docker', 'run', '--rm', '--network', 'none', '-v', self.volume + ':/data',
                '--entrypoint', 'python3', self.images['old']['id'], '-c', seed)
        command(*self.compose, 'up', '-d', '--no-build', '--pull', 'never')
        wait_for(lambda: self.ready())

    def container(self):
        identity = command(*self.compose, 'ps', '-a', '-q', 'hexclaw').stdout.decode().strip()
        return docker_json('inspect', identity)[0]

    def ready(self):
        c = self.container()
        return c['State']['Running'] and command('docker', 'exec', c['Id'], 'python3', '-c',
            "import urllib.request;urllib.request.urlopen('http://127.0.0.1:16060/health')", check=False).returncode == 0

    def backup_command(self, *extra):
        return [sys.executable, str(ROOT / 'backup.py'), 'backup', '--project-dir', str(self.project),
                '--output', str(self.project / 'backups'), *extra]

    def deploy_command(self, image='next'):
        return [sys.executable, str(ROOT / 'deploy.py'), '--project-dir', str(self.project),
                '--target-config', str(self.settings), '--image', self.images[image]['digest'],
                '--commit', self.next, '--run-id', 'isolated-test']

    def receipt(self):
        files = [p for p in (self.project / '.hexclaw-deploy').glob('*.json') if not p.name.endswith('.compose.json') and p.name != 'current.json']
        return json.loads(max(files, key=lambda p: p.stat().st_mtime_ns).read_text())

    def observed_deploy_command(self):
        """仅观察真实维护锁的进入时机，文件、Docker 和 CLI 均真实执行。"""
        marker = self.project / 'waiting-for-lock'
        wrapper = self.project / 'observed_deploy.py'
        wrapper.write_text('import contextlib,pathlib,sys\n'
                          'sys.path.insert(0,' + repr(str(ROOT)) + ')\nimport deploy\n'
                          'original=deploy.maintenance_lock\n'
                          '@contextlib.contextmanager\n'
                          'def observed(project):\n'
                          ' pathlib.Path(' + repr(str(marker)) + ').write_text("waiting")\n'
                          ' with original(project): yield\n'
                          'deploy.maintenance_lock=observed\nsys.exit(deploy.main())\n')
        return [sys.executable, str(wrapper), *self.deploy_command()[2:]], marker

    def read_data(self, volume=None):
        script = """import json,sqlite3,pathlib
p=pathlib.Path('/data/.hexclaw')
db=sqlite3.connect(str(p/'data.db'))
print(json.dumps({'receipts':db.execute('SELECT id,state FROM receipts ORDER BY id').fetchall(),'schema':db.execute('SELECT MAX(version) FROM schema_migrations').fetchone()[0],'attachment':(p/'objects/original.txt').read_text(),'memory':(p/'memory/entries.json').read_text(),'events':(p/'memory/events.json').read_text(),'config':json.loads((p/'hexclaw.yaml').read_text()),'master_key':(p/'master.key').read_text(),'log':(p/'logs/hexclaw.log').read_text(),'knowledge':(p/'knowledge/original.txt').read_text()}))
"""
        return json.loads(command('docker', 'run', '--rm', '--network', 'none', '-v', (volume or self.volume) + ':/data',
                         '--entrypoint', 'python3', self.images['old']['id'], '-c', script).stdout)

    def test_backup_restores_wal_assets_and_memory_without_starting_service(self):
        self.start()
        original = self.container()['Id']
        result = json.loads(command(*self.backup_command()).stdout)
        self.assertTrue(result['local_complete'] and result['service_restored'])
        self.assertEqual(original, self.container()['Id'])
        self.assertTrue(self.ready())
        archive = self.project / 'backups' / result['archive']
        with tarfile.open(archive) as outer:
            with tarfile.open(fileobj=io.BytesIO(outer.extractfile('home.tar.gz').read()), mode='r:gz') as inner:
                self.assertIn('./.hexclaw/data.db-wal', inner.getnames())
                self.assertGreater(inner.getmember('./.hexclaw/data.db-wal').size, 0)
        restored = self.name + '-restored'
        self.volumes.append(restored)
        args = [sys.executable, ROOT / 'backup.py', 'restore', '--archive', archive, '--sha256', result['sha256'], '--volume', restored]
        value = json.loads(command(*args).stdout)
        self.assertFalse(value['service_started'])
        self.assertEqual([], command('docker', 'ps', '-aq', '--filter', 'volume=' + restored).stdout.decode().split())
        self.assertEqual(self.read_data(), self.read_data(restored))
        self.assertEqual([['original-unknown', 'unknown']], self.read_data(restored)['receipts'])
        self.assertNotEqual(0, command(*args, check=False).returncode)
        self.assertEqual(self.read_data(), self.read_data(restored))

    def test_archive_failure_restarts_original_container(self):
        self.start('archive-fail')
        original = self.container()['Id']
        self.assertNotEqual(0, command(*self.backup_command(), check=False).returncode)
        report = json.loads(next((self.project / 'backups').glob('*.json')).read_text())
        self.assertFalse(report['local_complete'])
        self.assertTrue(report['service_restored'])
        self.assertEqual(original, self.container()['Id'])
        self.assertTrue(wait_for(self.ready))

    def test_snapshot_rejects_changed_volume_during_verification(self):
        self.start()
        original = self.container()['Id']
        boundary = self.project / 'boundary'
        boundary.mkdir()
        docker = boundary / 'docker'
        real_docker = shutil.which('docker')
        self.assertIsNotNone(real_docker)
        marker = boundary / 'captured'
        # 在原卷复制之后、校验读取之前改变隔离卷中的真实文件。
        mutation = ['run', '--rm', '--network', 'none', '-v', self.volume + ':/data',
                    '--entrypoint', 'python3', self.images['old']['id'], '-c',
                    "from pathlib import Path; Path('/data/.hexclaw/objects/original.txt').write_text('changed after capture')"]
        docker.write_text('#!/usr/bin/env python3\n'
                          'import os, pathlib, subprocess, sys\n'
                          f'docker = {real_docker!r}\n'
                          f'marker = pathlib.Path({str(marker)!r})\n'
                          'args = sys.argv[1:]\n'
                          "if args[:1] == ['run'] and args[-3:] == ['-cf', '-', '.']:\n"
                          '    if marker.exists():\n'
                          f'        subprocess.run([docker, *{mutation!r}], check=True)\n'
                          '    else:\n'
                          '        marker.touch()\n'
                          'os.execv(docker, [docker, *args])\n')
        docker.chmod(0o755)
        env = dict(os.environ, PATH=str(boundary) + os.pathsep + os.environ['PATH'])
        result = command(*self.backup_command(), env=env, check=False)
        self.assertNotEqual(0, result.returncode)
        self.assertIn(b'The data volume changed during snapshot capture', result.stderr)
        backups = self.project / 'backups'
        report = json.loads(next(backups.glob('*.json')).read_text())
        self.assertFalse(report['local_complete'])
        self.assertTrue(report['service_restored'])
        self.assertFalse(list(backups.glob('*.tar')))
        self.assertEqual(original, self.container()['Id'])
        self.assertTrue(wait_for(self.ready))

    def test_remote_failure_does_not_claim_replication(self):
        self.start()
        boundary = self.project / 'boundary'
        boundary.mkdir()
        (boundary / 'ssh').write_text('#!/bin/sh\nexit 23\n')
        (boundary / 'ssh').chmod(0o755)
        env = dict(os.environ, PATH=str(boundary) + os.pathsep + os.environ['PATH'])
        self.assertNotEqual(0, command(*self.backup_command('--remote-host', 'fixture.invalid', '--remote-dir', '/backup'), env=env, check=False).returncode)
        report = json.loads(next((self.project / 'backups').glob('*.json')).read_text())
        self.assertTrue(report['local_complete'] and report['service_restored'])
        self.assertFalse(report['remote_complete'])
        self.assertTrue(wait_for(self.ready))

    def test_interrupt_during_stop_restores_original(self):
        self.start()
        original = self.container()['Id']
        process = subprocess.Popen(self.backup_command(), stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            wait_for(lambda: command('docker', 'exec', original, 'test', '-f', '/data/.hexclaw/stopping', check=False).returncode == 0)
            process.send_signal(signal.SIGTERM)
            _, stderr = process.communicate(timeout=20)
            self.assertEqual(130, process.returncode, stderr.decode())
            self.assertEqual(original, self.container()['Id'])
            self.assertTrue(wait_for(self.ready))
        finally:
            if process.poll() is None:
                process.kill()
                process.wait()

    def test_lock_discards_superseded_commit_without_stopping(self):
        self.start()
        original = self.container()['Id']
        with (self.project / '.hexclaw-maintenance.lock').open('a') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            invocation, marker = self.observed_deploy_command()
            process = subprocess.Popen(invocation, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                wait_for(marker.exists)
                command('git', '-C', self.git, 'update-ref', 'refs/heads/deploy', self.first)
                fcntl.flock(lock, fcntl.LOCK_UN)
                stdout, stderr = process.communicate(timeout=30)
                self.assertEqual(0, process.returncode, stderr.decode())
                self.assertEqual('superseded', json.loads(stdout)['status'])
            finally:
                if process.poll() is None:
                    process.kill()
                    process.wait()
        self.assertEqual(original, self.container()['Id'])
        self.assertEqual(self.images['old']['id'], self.container()['Image'])
        self.assertTrue(self.ready())

    def test_waiting_deployment_reads_updated_target_configuration(self):
        self.start()
        original = self.container()['Id']
        command('git', '-C', self.git, 'update-ref', 'refs/heads/maintenance', self.first)
        invocation, marker = self.observed_deploy_command()
        with (self.project / '.hexclaw-maintenance.lock').open('a') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            process = subprocess.Popen(invocation, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                wait_for(marker.exists)
                configuration = json.loads(self.settings.read_text())
                configuration['ref'] = 'refs/heads/maintenance'
                self.settings.write_text(json.dumps(configuration))
                fcntl.flock(lock, fcntl.LOCK_UN)
                stdout, stderr = process.communicate(timeout=30)
                self.assertEqual(0, process.returncode, stderr.decode())
                self.assertEqual('superseded', json.loads(stdout)['status'])
            finally:
                if process.poll() is None:
                    process.kill()
                    process.wait()
        self.assertEqual(original, self.container()['Id'])
        self.assertTrue(self.ready())

    def test_waiting_deployment_preserves_new_image_at_the_same_revision(self):
        self.start()
        initial = self.container()['Image']
        local_tag = self.repository + ':worktree-' + self.name
        self.tags.append(local_tag)
        command('docker', 'build', '--quiet', '--tag', local_tag,
                '--build-arg', 'REVISION=' + self.next,
                '--build-arg', 'FIXTURE_VARIANT=' + self.name, self.build, timeout=180)
        local_image = docker_json('image', 'inspect', local_tag)[0]['Id']
        self.assertNotEqual(local_image, self.images['next']['id'])

        with (self.project / '.hexclaw-maintenance.lock').open('a') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            invocation, marker = self.observed_deploy_command()
            with subprocess.Popen(invocation, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as queued:
                try:
                    wait_for(marker.exists)
                    command(*self.compose, 'up', '-d', '--no-build', '--no-deps', '--pull', 'never',
                            'hexclaw', env=dict(os.environ, HEXCLAW_IMAGE=local_tag))
                    wait_for(self.ready)
                    local_container = self.container()['Id']
                finally:
                    fcntl.flock(lock, fcntl.LOCK_UN)
                stdout, stderr = queued.communicate(timeout=60)
                self.assertEqual(0, queued.returncode, stderr.decode())
        skipped = json.loads(stdout)
        self.assertEqual(('superseded', 'previous_image_changed', initial, local_image),
                         (skipped['status'], skipped['superseded_reason'],
                          skipped['expected_previous_image_id'], skipped['observed_previous_image_id']))
        self.assertEqual(local_container, self.container()['Id'])

        before = self.read_data()
        accepted = json.loads(command(*self.deploy_command(), '--expected-previous-image-id', local_image).stdout)
        self.assertEqual(('deployed', local_image, self.images['next']['id']),
                         (accepted['status'], accepted['previous_image_id'], self.container()['Image']))
        self.assertEqual(before, self.read_data())

    def test_current_only_cleanup_preserves_data_and_reuses_final_result(self):
        tag = self.repository + ':retention-old'
        self.tags.append(tag)
        command('docker', 'build', '--quiet', '--tag', tag, '--build-arg', 'REVISION=' + self.first,
                '--build-arg', 'FIXTURE_VARIANT=' + self.name, self.build, timeout=180)
        command('docker', 'push', tag)
        image = docker_json('image', 'inspect', tag)[0]
        self.images['retention-old'] = {'id': image['Id'], 'digest': image['RepoDigests'][0]}
        self.start('retention-old')
        legacy = self.project / 'retired' / 'backups'
        archived = json.loads(command(*self.backup_command('--output', legacy)).stdout)
        pending = json.loads(command(*self.backup_command('--output', legacy)).stdout)
        state = legacy.parent / '.hexclaw-deploy'
        state.mkdir()
        (state / '20261115T000000Z-00000000.json').write_text(json.dumps({
            'status': 'recovery_required', 'backup': pending,
        }))
        unmanaged = self.project / 'backups'
        unmanaged.mkdir()
        for filename in (archived['archive'], Path(archived['archive']).with_suffix('.json').name):
            shutil.copyfile(legacy / filename, unmanaged / filename)
        unrelated = legacy / 'other-service.tar'
        unrelated.write_bytes(b'independent backup')
        foreign = legacy / 'hexclaw-20261115T000001Z-00000001.tar'
        with tarfile.open(legacy / archived['archive'], 'r:') as snapshot:
            files = {entry.name: snapshot.extractfile(entry).read() for entry in snapshot if entry.isfile()}
        foreign_compose = json.loads(files['compose.json'])
        foreign_compose['name'] = 'other-compose-project'
        files['compose.json'] = json.dumps(foreign_compose).encode()
        manifest = json.loads(files['manifest.json'])
        manifest['snapshot_id'] = foreign.stem
        manifest['files']['compose.json'] = hashlib.sha256(files['compose.json']).hexdigest()
        files['manifest.json'] = json.dumps(manifest).encode()
        with tarfile.open(foreign, 'w') as snapshot:
            for name, content in files.items():
                entry = tarfile.TarInfo(name)
                entry.size = len(content)
                snapshot.addfile(entry, io.BytesIO(content))
        foreign.with_suffix('.json').write_text(json.dumps(dict(
            archived, snapshot_id=foreign.stem, archive=foreign.name, sha256=hashlib.sha256(foreign.read_bytes()).hexdigest(),
        )))
        configuration = json.loads(self.settings.read_text())
        configuration['development_retention'] = 'current_only'
        configuration['legacy_backup_directories'] = ['retired/backups']
        self.settings.write_text(json.dumps(configuration))
        old_container = self.container()['Id']
        before = self.read_data()
        result = json.loads(command(*self.deploy_command()).stdout)
        self.assertEqual('deployed', result['status'])
        self.assertEqual('current_only', result['retention']['policy'])
        self.assertNotEqual(0, command('docker', 'inspect', old_container, check=False).returncode)
        self.assertNotEqual(0, command('docker', 'image', 'inspect', image['Id'], check=False).returncode)
        self.assertEqual(before, self.read_data())
        self.assertFalse((legacy / archived['archive']).exists(), 'completed legacy backup was missed')
        self.assertFalse((legacy / archived['archive']).with_suffix('.json').exists())
        self.assertTrue((legacy / pending['archive']).is_file())
        self.assertTrue((legacy / pending['archive']).with_suffix('.json').is_file())
        self.assertEqual(b'independent backup', unrelated.read_bytes())
        self.assertTrue(foreign.is_file())
        self.assertTrue(foreign.with_suffix('.json').is_file())
        self.assertEqual(1, result['retention']['removed_legacy_archives'])
        self.assertEqual({archived['archive'], 'latest-deployment.tar'}, {p.name for p in unmanaged.glob('*.tar')})
        late = json.loads(command(*self.backup_command('--output', legacy)).stdout)
        latest = unmanaged / 'latest-deployment.tar'
        snapshot_stat = latest.stat()
        current_container = self.container()
        invocation = self.deploy_command()
        invocation[-1] = 'manual-verification'
        with (legacy.parent / '.hexclaw-maintenance.lock').open('a') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            blocked = command(*invocation, check=False)
            self.assertNotEqual(0, blocked.returncode)
            self.assertIn(b'under maintenance', blocked.stderr)
            self.assertTrue((legacy / late['archive']).is_file())
            current = self.project / '.hexclaw-deploy' / 'current.json'
            self.assertEqual(result['actions_run'], json.loads(current.read_text())['actions_run'])
        reused = json.loads(command(*invocation).stdout)
        self.assertTrue(reused['reused'])
        self.assertEqual('manual-verification', reused['actions_run'])
        self.assertFalse((legacy / late['archive']).exists(), 'reuse missed a completed legacy backup')
        self.assertFalse((legacy / late['archive']).with_suffix('.json').exists())
        self.assertEqual(2, reused['retention']['removed_legacy_archives'])
        self.assertTrue((legacy / pending['archive']).is_file())
        self.assertTrue(foreign.is_file())
        repeated = json.loads(command(*invocation).stdout)
        self.assertEqual(reused['retention'], repeated['retention'])
        after = self.container()
        self.assertEqual(current_container['Id'], after['Id'])
        self.assertEqual(current_container['State']['StartedAt'], after['State']['StartedAt'])
        self.assertEqual(snapshot_stat.st_mtime_ns, latest.stat().st_mtime_ns)
        self.assertEqual(before, self.read_data())

    def test_successful_deployment_retains_identity_and_data(self):
        self.start()
        previous = self.container()
        self.assertFalse(previous['HostConfig'].get('Init'))
        before = self.read_data()
        value = json.loads(command(*self.deploy_command()).stdout)
        current = self.container()
        self.assertEqual('deployed', value['status'])
        self.assertEqual(self.images['next']['id'], current['Image'])
        self.assertTrue(current['HostConfig']['Init'])
        for key in ('CapAdd', 'CapDrop', 'SecurityOpt', 'MaskedPaths', 'ReadonlyPaths',
                    'NetworkMode', 'PortBindings', 'Binds'):
            self.assertEqual(previous['HostConfig'].get(key), current['HostConfig'].get(key), key)
        self.assertEqual(previous['Mounts'], current['Mounts'])
        recovery = [p for p in (self.project / '.hexclaw-deploy').glob('*.compose.json')
                    if p.name != 'current.compose.json']
        self.assertEqual(1, len(recovery))
        saved = json.loads(recovery[0].read_text())
        self.assertEqual(previous['HostConfig'].get('Init') is True, saved['services']['hexclaw']['init'])
        self.assertEqual(before, self.read_data())
        self.assertEqual(value['baseline'], value['verification'])
        self.assertTrue(self.ready())

    def test_retention_retry_keeps_current_container_and_data(self):
        tag = self.repository + ':retry-old'
        self.tags.append(tag)
        command('docker', 'build', '--quiet', '--tag', tag, '--build-arg', 'REVISION=' + self.first,
                '--build-arg', 'FIXTURE_VARIANT=' + self.name, self.build, timeout=180)
        command('docker', 'push', tag)
        image = docker_json('image', 'inspect', tag)[0]
        self.images['retry-old'] = {'id': image['Id'], 'digest': image['RepoDigests'][0]}
        self.start('retry-old')
        legacy = self.project / 'retired' / 'backups'
        archived = json.loads(command(*self.backup_command('--output', legacy)).stdout)
        configuration = json.loads(self.settings.read_text())
        configuration['development_retention'] = 'current_only'
        configuration['legacy_backup_directories'] = ['retired/backups']
        self.settings.write_text(json.dumps(configuration))
        before = self.read_data()
        with (legacy.parent / '.hexclaw-maintenance.lock').open('a') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            result = command(*self.deploy_command(), check=False)
            self.assertNotEqual(0, result.returncode)
            self.assertIn(b'backup directory\'s project is under maintenance', result.stderr)
            self.assertEqual('deployed_retention_pending', self.receipt()['status'])
            self.assertTrue((legacy / archived['archive']).is_file())
            current_container = self.container()['Id']
            self.assertTrue(self.ready())
            self.assertEqual(before, self.read_data())
        resumed = json.loads(command(*self.deploy_command()).stdout)
        self.assertEqual('deployed', resumed['status'])
        self.assertTrue(resumed['resumed'])
        self.assertEqual(current_container, self.container()['Id'])
        self.assertEqual(before, self.read_data())
        self.assertEqual(1, resumed['retention']['removed_legacy_archives'])
        self.assertFalse((legacy / archived['archive']).exists())
        self.assertNotEqual(0, command('docker','image','inspect',image['Id'],check=False).returncode)

    def test_prestart_failure_restores_old_program_on_original_data(self):
        self.start()
        before = self.read_data()
        boundary = self.project / 'boundary'
        boundary.mkdir()
        # 仓库边界第二次查询时模拟候选镜像被清理，后续 Compose create 真实失败。
        script = ('#!' + sys.executable + '\nimport pathlib,subprocess,sys\n'
                  'p=pathlib.Path(__file__).with_name("calls")\n'
                  'n=int(p.read_text())+1 if p.exists() else 1\np.write_text(str(n))\n'
                  'if n==2:\n subprocess.run(' + repr([shutil.which('docker'), 'image', 'rm',
                   self.repository + ':next', self.images['next']['digest']]) + ',stdout=subprocess.DEVNULL,check=True)\n'
                  'sys.exit(subprocess.call(' + repr([shutil.which('git')]) + '+sys.argv[1:]))\n')
        (boundary / 'git').write_text(script)
        (boundary / 'git').chmod(0o755)
        env = dict(os.environ, PATH=str(boundary) + os.pathsep + os.environ['PATH'])
        try:
            result = command(*self.deploy_command(), env=env, check=False)
            self.assertNotEqual(0, result.returncode)
            report = self.receipt()
            self.assertEqual('failed_before_start', report['status'])
            self.assertTrue(report['original_service_restored'])
            self.assertEqual(self.images['old']['id'], self.container()['Image'])
            self.assertEqual(before, self.read_data())
            self.assertTrue(self.ready())
        finally:
            command('docker', 'pull', self.images['next']['digest'])

    def test_started_failure_retains_migrated_data_and_receipt(self):
        self.start()
        self.assertNotEqual(0, command(*self.deploy_command('crash'), check=False).returncode)
        report = self.receipt()
        self.assertEqual('recovery_required', report['status'])
        self.assertEqual(self.images['crash']['id'], self.container()['Image'])
        data = self.read_data()
        self.assertEqual(2, data['schema'])
        self.assertEqual([['new-process', 'unknown'], ['original-unknown', 'unknown']], data['receipts'])
        self.assertEqual('original attachment', data['attachment'])

    def test_unresolved_recovery_blocks_next_deployment_and_preserves_backup(self):
        self.start()
        self.assertNotEqual(0, command(*self.deploy_command('crash'), check=False).returncode)
        saved = self.receipt()
        before = self.read_data()
        archive = self.project / 'backups' / saved['backup']['archive']
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        self.assertNotEqual(0, command(*self.deploy_command(), check=False).returncode)
        self.assertEqual('recovery_required', self.receipt()['status'])
        self.assertEqual(saved, self.receipt())
        self.assertEqual(before, self.read_data())
        self.assertTrue(archive.exists())
        self.assertEqual(digest, hashlib.sha256(archive.read_bytes()).hexdigest())


class ImageRetention(unittest.TestCase):
    """仅使用独立镜像和容器验证清理，不启动服务或创建 Git 引用。"""

    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory(prefix='hexclaw-image-retention-')
        self.root = Path(self.temporary.name)
        self.repository = 'hexclaw-retention-' + uuid.uuid4().hex[:10]
        self.tags, self.images, self.containers = [], [], []
        self.addCleanup(self.cleanup)
        with mock.patch.object(sys, 'path', [str(ROOT), *sys.path]):
            self.deploy = __import__('deploy')
        self.old_tag = self.repository + '/application:old'
        self.new_tag = self.repository + '/application:current'
        for tag in (self.old_tag, self.new_tag):
            (self.root / 'Dockerfile').write_text('FROM scratch\nLABEL fixture.identity=' + uuid.uuid4().hex + '\nCMD ["/unused"]\n')
            command('docker', 'build', '--quiet', '--tag', tag, self.root)
            self.tags.append(tag)
            self.images.append(docker_json('image', 'inspect', tag)[0]['Id'])
        self.old_id, self.new_id = self.images
        identity = command('docker', 'create', self.old_id).stdout.decode().strip()
        self.containers.append(identity)
        self.old = docker_json('inspect', identity)[0]
        self.assertEqual(self.old_id, self.old['Config']['Image'])
        command('docker', 'rm', identity)

    def cleanup(self):
        for identity in self.containers:
            command('docker', 'rm', identity, check=False)
        for reference in self.tags + self.images:
            command('docker', 'image', 'rm', reference, check=False)
        self.temporary.cleanup()

    def retain(self, reference):
        args = type('Args', (), {'project_dir': self.root, 'include': []})()
        state = self.root / '.hexclaw-deploy'
        state.mkdir(exist_ok=True)
        report_file = state / '20261114T000000Z-00000000.json'
        report = {'commit': '0' * 40, 'image': self.new_tag, 'image_id': self.new_id,
                  'previous_image_id': self.old_id, 'previous_image': reference, 'verification': {}}
        real_run = self.deploy.run

        def run(arguments, **kwargs):
            if arguments == ['isolated-compose', 'config', '--format', 'json']:
                return json.dumps({'services': {'hexclaw': {'image': self.new_tag}}}).encode()
            return real_run(arguments, **kwargs)

        def snapshot(arguments, **kwargs):
            archive = arguments.output / 'fixture.tar'
            archive.write_bytes(b'isolated snapshot')
            return {'archive': archive.name, 'sha256': hashlib.sha256(archive.read_bytes()).hexdigest()}

        # 快照端口使用合成字节；镜像查询、引用解除和删除全部经过真实 Docker。
        with self.deploy.maintenance_lock(self.root), \
                mock.patch.object(self.deploy, 'compose_args', return_value=['isolated-compose']), \
                mock.patch.object(self.deploy, 'run', side_effect=run), \
                mock.patch.object(self.deploy, 'backup', side_effect=snapshot), \
                mock.patch.object(self.deploy, 'wait_service', return_value={}):
            result = self.deploy.retain_development_state(
                args, {'development_retention': 'current_only'}, report, report_file, self.new_id)
        self.assertEqual(self.new_id, docker_json('image', 'inspect', self.new_tag)[0]['Id'])
        return result

    def test_raw_id_previous_service_is_removed_through_its_verified_reference(self):
        reference = self.deploy.previous_image_reference(self.old, self.old_tag)
        self.assertEqual(self.old_tag, reference)
        result = self.retain(reference)
        self.assertEqual(1, result['removed_images'])
        self.assertEqual(0, result['preserved_shared_images'])
        self.assertNotEqual(0, command('docker', 'image', 'inspect', self.old_id, check=False).returncode)

    def test_other_repository_shared_reference_is_preserved(self):
        shared = self.repository + '/other-service:shared'
        command('docker', 'tag', self.old_id, shared)
        self.tags.append(shared)
        reference = self.deploy.previous_image_reference(self.old, self.old_tag)
        result = self.retain(reference)
        self.assertEqual(1, result['preserved_shared_images'])
        self.assertEqual(self.old_id, docker_json('image', 'inspect', shared)[0]['Id'])
        self.assertNotEqual(0, command('docker', 'image', 'inspect', self.old_tag, check=False).returncode)

    def test_any_container_reference_keeps_the_old_image(self):
        identity = command('docker', 'create', self.old_id).stdout.decode().strip()
        self.containers.append(identity)
        reference = self.deploy.previous_image_reference(self.old, self.old_tag)
        result = self.retain(reference)
        self.assertEqual(1, result['preserved_in_use_images'])
        self.assertEqual(self.old_id, docker_json('image', 'inspect', self.old_tag)[0]['Id'])
        self.assertEqual(self.old_id, docker_json('inspect', identity)[0]['Image'])

    def test_moved_compose_tag_does_not_claim_the_previous_image(self):
        shared = self.repository + '/other-service:shared'
        command('docker', 'tag', self.old_id, shared)
        self.tags.append(shared)
        command('docker', 'tag', self.new_id, self.old_tag)
        reference = self.deploy.previous_image_reference(self.old, self.old_tag)
        self.assertEqual(self.old_id, reference)
        result = self.retain(reference)
        self.assertEqual(0, result['removed_images'])
        self.assertEqual(1, result['preserved_shared_images'])
        self.assertEqual(self.new_id, docker_json('image', 'inspect', self.old_tag)[0]['Id'])
        self.assertEqual(self.old_id, docker_json('image', 'inspect', shared)[0]['Id'])


if __name__ == '__main__':
    unittest.main(verbosity=2)
