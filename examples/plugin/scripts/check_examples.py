#!/usr/bin/env python3
"""Check real artifacts against the frozen old and current SDK hosts."""
import argparse
import os
from pathlib import Path
import subprocess
import sys
from test_examples import inventory

ROOT = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser()
parser.add_argument('--group', default='all')
parser.add_argument('--mode', choices=['dual', 'v2'], default='dual')
args = parser.parse_args()
os.environ.pop("MAKEFLAGS", None)
os.environ.pop("MAKELEVEL", None)
inventory()
folder = ROOT / 'bin'
options = []
if args.mode == 'v2':
    folder /= 'v2'
    options.append('--only')
subprocess.run([sys.executable, ROOT.parents[1] / 'internal/pluginhost/testdata/abi_matrix/check.py',
                '--examples', folder, '--group', args.group, *options], check=True)
