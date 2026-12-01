#!/usr/bin/env python3
"""analyze_captures.py — turn a capture directory into a readable protocol
report, so the gateway can be pointed at the real endpoints.

Reads every `*.json` flow produced by capy_capture.py and prints:

  * a per-host/path/method endpoint table with status and sizes
  * the union of request headers (which headers are actually sent)
  * request body shapes (top-level keys + types)
  * response body shapes for JSON responses
  * the first N SSE/NDJSON frames per streaming endpoint
  * websocket frame samples

Usage:
  python analyze_captures.py capture/out/20261201-163000
"""
from __future__ import annotations

import json
import os
import sys
from collections import defaultdict


def load_flows(d: str) -> list[dict]:
    flows = []
    for name in sorted(os.listdir(d)):
        if not name.endswith('.json') or name.startswith('ws_'):
            continue
        try:
            with open(os.path.join(d, name), encoding='utf-8') as f:
                flows.append(json.load(f))
        except Exception:
            continue
    return flows


def shape(v, depth=0):
    """Describe a JSON value's shape compactly."""
    if depth > 3:
        return '...'
    if isinstance(v, dict):
        return '{' + ', '.join('%s: %s' % (k, shape(x, depth + 1)) for k, x in list(v.items())[:20]) + '}'
    if isinstance(v, list):
        if not v:
            return '[]'
        return '[' + shape(v[0], depth + 1) + (' x%d' % len(v) if len(v) > 1 else '') + ']'
    if isinstance(v, str):
        return 'str' if len(v) < 60 else 'str(%d)' % len(v)
    return type(v).__name__


def main():
    if len(sys.argv) < 2:
        print('usage: analyze_captures.py <capture-dir>', file=sys.stderr)
        sys.exit(2)
    d = sys.argv[1]
    flows = load_flows(d)
    if not flows:
        print('no flows in', d, file=sys.stderr)
        sys.exit(1)

    print('=' * 78)
    print('CAPTURE REPORT  %s   (%d flows)' % (d, len(flows)))
    print('=' * 78)

    # --- endpoint table ------------------------------------------------------
    print('\n## Endpoints\n')
    groups = defaultdict(list)
    for f in flows:
        groups[(f['host'], f['method'], f['path'])].append(f)
    for (host, method, path), items in sorted(groups.items()):
        statuses = ','.join(sorted({str(i.get('response_status')) for i in items}))
        ctypes = ','.join(sorted({i.get('response_content_type', '') for i in items if i.get('response_content_type')}))
        print('  %-6s %s%s  [%s] %s' % (method, host, path, statuses, ctypes))

    # --- request headers -----------------------------------------------------
    print('\n## Request headers sent\n')
    hdr = defaultdict(int)
    for f in flows:
        for k, _ in f.get('request_headers', []):
            hdr[k] += 1
    for k, n in sorted(hdr.items(), key=lambda x: -x[1]):
        print('  %-34s %d' % (k, n))

    # --- request bodies ------------------------------------------------------
    print('\n## Request body shapes\n')
    seen = set()
    for f in flows:
        if f['method'] in ('GET', 'HEAD'):
            continue
        key = (f['host'], f['method'], f['path'])
        if key in seen:
            continue
        seen.add(key)
        body = (f.get('request_body') or '').strip()
        label = '%s %s%s' % (f['method'], f['host'], f['path'])
        if not body:
            print('  %s\n    <empty>' % label)
            continue
        try:
            print('  %s\n    %s' % (label, shape(json.loads(body))))
        except Exception:
            print('  %s\n    <non-json: %d bytes> %s' % (label, len(body), body[:160].replace('\n', ' ')))

    # --- streaming frames ----------------------------------------------------
    print('\n## Streaming frames (first 5 per endpoint)\n')
    seen = set()
    for f in flows:
        frames = f.get('sse_frames') or []
        if not frames:
            continue
        key = (f['host'], f['path'])
        if key in seen:
            continue
        seen.add(key)
        print('  --- %s%s  (%d frames) ---' % (f['host'], f['path'], len(frames)))
        for fr in frames[:5]:
            print('    ' + fr.replace('\n', '\\n')[:300])
        print()

    # --- websockets ----------------------------------------------------------
    print('## WebSocket frames\n')
    ws_files = [n for n in sorted(os.listdir(d)) if n.startswith('ws_') and n.endswith('.jsonl')]
    if not ws_files:
        print('  (none)')
    for name in ws_files[:10]:
        with open(os.path.join(d, name), encoding='utf-8') as f:
            lines = [l for l in f if l.strip()]
        print('  %s  %d frames' % (name, len(lines)))
        for line in lines[:5]:
            try:
                rec = json.loads(line)
                print('    %-14s %s' % (rec['direction'], rec['payload'][:200].replace('\n', '\\n')))
            except Exception:
                pass
        print()


if __name__ == '__main__':
    main()
