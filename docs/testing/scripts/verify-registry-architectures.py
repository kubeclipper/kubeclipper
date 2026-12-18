import argparse
import gzip
import hashlib
import io
import json
from pathlib import Path
import struct
import tarfile

parser = argparse.ArgumentParser(description='Verify amd64 and arm64 Registry binaries in the bootstrap archive.')
parser.add_argument('--bundle', required=True, help='Registry bootstrap archive')
parser.add_argument('--output', required=True, help='JSON evidence output file')
args = parser.parse_args()
with tarfile.open(args.bundle, 'r:gz') as archive:
    files = {member.name: archive.extractfile(member).read()
             for member in archive if member.isfile()}


def blob(digest):
    data = files['blobs/' + digest.replace(':', '/')]
    assert 'sha256:' + hashlib.sha256(data).hexdigest() == digest
    return data


index = json.loads(files['index.json'])
assert len(index['manifests']) == 1
platforms = json.loads(blob(index['manifests'][0]['digest']))['manifests']
records = []
for arch, expected in [('amd64', 62), ('arm64', 183)]:
    selected = [p for p in platforms if p['platform']['os'] == 'linux'
                and p['platform']['architecture'] == arch]
    assert len(selected) == 1
    image = json.loads(blob(selected[0]['digest']))
    config = json.loads(blob(image['config']['digest']))
    assert config['os'] == 'linux' and config['architecture'] == arch
    metadata = json.loads(config['config']['Labels']['io.kubeclipper.package.manifest'])
    assert metadata['schemaVersion'] == 2
    assert metadata['kind'] == 'bootstrap' and metadata['name'] == 'registry'
    assert metadata['platform']['os'] == 'linux' and metadata['platform']['arch'] == arch
    content, = [c for c in metadata['contents'] if c['name'] == 'registry']
    assert content['file'] == 'registry'
    i, = [i for i, layer in enumerate(image['layers']) if layer['digest'] == content['layerDigest']]
    assert image['layers'][i]['mediaType'] == 'application/vnd.oci.image.layer.v1.tar+gzip'
    raw = gzip.decompress(blob(content['layerDigest']))
    assert 'sha256:' + hashlib.sha256(raw).hexdigest() == config['rootfs']['diff_ids'][i]
    with tarfile.open(fileobj=io.BytesIO(raw), mode='r:') as payload:
        member, = payload.getmembers()
        assert member.isfile() and member.name == 'opt/kubeclipper/resource/registry'
        binary = payload.extractfile(member).read()
    assert binary[:4] == b'\x7fELF'
    actual = struct.unpack('<H', binary[18:20])[0]
    assert actual == expected, (arch, actual)
    digest = 'sha256:' + hashlib.sha256(binary).hexdigest()
    assert content['digest'] == digest
    records.append({'platform': 'linux/' + arch, 'elfMachine': actual,
                    'imageConfigOS': config.get('os'), 'imageConfigArch': config.get('architecture'),
                    'binaryDigest': digest, 'packageManifestDigestMatches': True})
Path(args.output).write_text(json.dumps(records, indent=2))
print(json.dumps(records, indent=2))
