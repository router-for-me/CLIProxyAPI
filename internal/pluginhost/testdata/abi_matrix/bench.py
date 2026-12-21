#!/usr/bin/env python3
"""Collect repeated native transport samples and reject incomplete or excessive copies."""
import argparse
import json
import tempfile
from pathlib import Path
import re
import statistics
import subprocess
import sys

CASES = ('small', 'same1', 'same8', 'different1', 'different8', 'read', 'write', 'two', 'read8', 'write8', 'two8', 'stream1', 'stream1000', 'reverse')
VERSIONS = ('ONLY_LEGACY', 'DUAL')


def check(raw):
    samples = {}
    for line in raw.splitlines():
        match = re.match(r'BenchmarkV2Native/(\w+)/(\w+)-\d+\s+', line)
        if not match:
            continue
        fields = line.split()[2:]
        row = dict(zip(fields[1::2], map(float, fields[::2])))
        samples.setdefault(match.groups(), []).append(row)
    for case in CASES:
        for version in VERSIONS:
            rows = samples.get((version, case), [])
            if len(rows) < 5:
                raise ValueError(f'{version}/{case}: missing samples')
            for row in rows:
                for metric in ('ns/op', 'cpu-us/op', 'maxrss', 'B/op', 'allocs/op', 'snapshot-B/op', 'native-allocs/op', 'native-B/op', 'transfer-B/op', 'business-B/op'):
                    if metric not in row:
                        raise ValueError(f'{case}: missing {metric}')
                if row['native-allocs/op'] < 1 or row['native-B/op'] <= 0:
                    raise ValueError(f'{case}: missing native allocation counters')
                if case == 'stream1000' and not row.get('frame-ns/op'):
                    raise ValueError('missing frame latency')
                if case.startswith('stream') and not row.get('first-ns/op'):
                    raise ValueError(f'{case}: missing first frame')
                if version == 'DUAL':
                    if case.startswith('stream') and row['transfer-B/op'] != 0:
                        raise ValueError('unexpected stream body copy')
                    if case == 'reverse' and row['transfer-B/op'] != 1024:
                        raise ValueError('unexpected stream delivery copy')
                    if case.startswith('stream') and row['snapshot-B/op'] != 65536:
                        raise ValueError('per-frame request copy')
                    if case in ('same1', 'same8', 'different1', 'different8', 'two', 'read', 'write', 'two8', 'read8', 'write8'):
                        rewrite = (8388608 if case.endswith('8') else 1048576) if case.startswith('write') else 0
                        if row['business-B/op'] != rewrite or row['transfer-B/op'] != rewrite:
                            raise ValueError(f'{case}: unexpected ownership copy')
                        limit = 131072 + rewrite
                        if row['B/op'] > limit:
                            raise ValueError(f'{case}: unexpected body copy')
        def med(ver, metric):
            return statistics.median(row[metric] for row in samples[ver, case])
        if case in ('same1', 'same8', 'different1', 'different8', 'stream1000', 'read', 'write', 'two', 'read8', 'write8', 'two8'):
            if med('DUAL', 'B/op') + med('DUAL', 'native-B/op') >= med('ONLY_LEGACY', 'B/op') + med('ONLY_LEGACY', 'native-B/op'):
                raise ValueError(f'{case}: total allocations did not improve')
            for metric in ('cpu-us/op', 'B/op'):
                if med('DUAL', metric) >= med('ONLY_LEGACY', metric):
                    raise ValueError(f'{case}: {metric} did not improve')
        print(case, ' '.join(f'{v} {med(v, "B/op"):,.0f} B/op {med(v, "cpu-us/op"):,.0f} CPU us/op' for v in VERSIONS))


def instrument(root, tmp):
    # Instrument the existing bridge calls in a temporary build only. Fail on source drift.
    points = {
        'internal/pluginhost/loader_unix.go': [('cMethod := C.CString(method)', 'Transfer(len(method)+1)'),
                                               ('cRequest = C.CBytes(request)', 'Transfer(len(request))'),
                                               ('out = C.GoBytes(response.ptr, C.int(response.len))', 'Copy(int(response.len))')],
        'internal/pluginhost/host_callbacks_unix.go': [('requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))', 'Copy(int(requestLen))'),
                                                       ('ptr := C.CBytes(resp)', 'Transfer(len(resp))')],
        'sdk/pluginabi/v2/native/channel.go': [('mem := alloc(sz + uintptr(n)*unsafe.Sizeof(rawView{}))', 'Alloc(int(sz + uintptr(n)*unsafe.Sizeof(rawView{})))')],
        'sdk/pluginabi/v2/value.go': [('b = bytes.Clone(b)', 'Copy(len(b))')],
        'internal/pluginhost/stream_bridge.go': [('chunk.Payload = bytes.Clone(chunk.Payload)', 'Copy(len(chunk.Payload))')],
    }
    mapping = {}
    for name, sites in points.items():
        source = root / name
        dest = tmp / source.name
        code = source.read_text().replace('import (', 'import (\n    "github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost/testdata/abi_matrix/meter"', 1)
        for statement, counter in sites:
            if code.count(statement) != 1:
                raise ValueError(f'counter site changed: {name}: {statement}')
            code = code.replace(statement, 'meter.' + counter + '; ' + statement)
        dest.write_text(code)
        mapping[str(source)] = str(dest)
    overlay = tmp / 'overlay.json'
    overlay.write_text(json.dumps({'Replace': mapping}))
    return overlay


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--collect', action='store_true')
    parser.add_argument('--check', action='store_true')
    parser.add_argument('--file', type=Path)
    args = parser.parse_args()
    if args.collect:
        root = Path(__file__).resolve().parents[4]
        with tempfile.TemporaryDirectory() as tmp:
            overlay = instrument(root, Path(tmp))
            raw = subprocess.check_output(['go', 'test', '-overlay', overlay, '-run', '^$', '-bench', '^BenchmarkV2Native$',
                                           '-benchmem', '-benchtime=1x', '-count=5', './internal/pluginhost'],
                                          text=True, cwd=root, timeout=230)
        if args.file:
            args.file.write_text(raw)
        else:
            sys.stdout.write(raw)
    elif args.file:
        raw = args.file.read_text()
    else:
        raw = sys.stdin.read()
    if args.check:
        check(raw)
