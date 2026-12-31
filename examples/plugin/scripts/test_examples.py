#!/usr/bin/env python3
"""Verify the build list against actual source entry points."""
from pathlib import Path
import subprocess
import os

ROOT = Path(__file__).resolve().parents[1]


def inventory():
    expected = set()
    for pattern in ('*/go/main.go', '*/c/src/plugin.c', '*/rust/src/lib.rs'):
        for path in ROOT.glob(pattern):
            expected.add('/'.join(path.relative_to(ROOT).parts[:2]))
    assert len(expected) == 52 and len({s.split('/')[0] for s in expected}) == 22
    actual = subprocess.check_output(['make', '-s', 'list'], cwd=ROOT, text=True, env={k: v for k, v in os.environ.items() if k not in ("MAKEFLAGS", "MAKELEVEL")}).splitlines()
    assert sorted(expected) == sorted(actual), (expected - set(actual), set(actual) - expected)


def check_special():
    for name in ('simple', 'codex-service-tier', 'frontend-auth-exclusive', 'host-callback-auth-files', 'request-lifecycle', 'scheduler', 'host-model-callback', 'claude-web-search-router'):
        assert (ROOT / name / 'go/binary.go').exists(), name
    for name in ('c/src/binary.c', 'rust/src/binary.rs'):
        assert (ROOT / 'simple' / name).exists(), name


if __name__ == '__main__':
    inventory()
    check_special()
