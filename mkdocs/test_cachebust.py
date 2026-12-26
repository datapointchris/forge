#!/usr/bin/env python3
"""Tests for hooks/cachebust.py, the template the mkdocs-shared die writes."""

import hashlib
import importlib.util
import tempfile
from pathlib import Path

# A site's mkdocs.yml loads the hook by path, so the test loads it the same way.
_spec = importlib.util.spec_from_file_location('cachebust', Path(__file__).parent / 'hooks' / 'cachebust.py')
assert _spec is not None and _spec.loader is not None
cachebust = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(cachebust)


class ExtraScript:
    """MkDocs 1.6's ExtraScriptValue, as far as the hook reads it: a path it may rewrite."""

    def __init__(self, path: str):
        self.path = path


def _hash(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()[:8]


def _config(docs_dir: Path, css: list[str], js: list) -> dict:
    return {'docs_dir': str(docs_dir), 'extra_css': css, 'extra_javascript': js}


def test_every_asset_form_carries_the_hash_of_its_current_bytes(docs_dir: Path):
    (docs_dir / 'extra.css').write_bytes(b'a {}')
    (docs_dir / 'search.js').write_bytes(b'let a;')
    (docs_dir / 'plain.js').write_bytes(b'let b;')

    wrapped = ExtraScript('search.js')
    config = cachebust.on_config(_config(docs_dir, ['extra.css'], [wrapped, 'plain.js']))

    assert config['extra_css'] == [f'extra.css?h={_hash(b"a {}")}']
    assert wrapped.path == f'search.js?h={_hash(b"let a;")}'
    assert config['extra_javascript'][1] == f'plain.js?h={_hash(b"let b;")}'

    (docs_dir / 'extra.css').write_bytes(b'a { color: red }')
    config = cachebust.on_config(_config(docs_dir, ['extra.css'], []))

    assert config['extra_css'] == [f'extra.css?h={_hash(b"a { color: red }")}']


def test_a_url_a_query_or_a_missing_file_is_left_as_written(docs_dir: Path):
    # A file named like the query value, so only the query rule keeps it unhashed.
    (docs_dir / 'extra.css?v=1').write_bytes(b'a {}')
    css = ['https://cdn.example.com/x.css', 'extra.css?v=1', 'absent.css']

    config = cachebust.on_config(_config(docs_dir, list(css), [ExtraScript('absent.js')]))

    assert config['extra_css'] == css
    assert config['extra_javascript'][0].path == 'absent.js'


if __name__ == '__main__':
    for test in (
        test_every_asset_form_carries_the_hash_of_its_current_bytes,
        test_a_url_a_query_or_a_missing_file_is_left_as_written,
    ):
        with tempfile.TemporaryDirectory() as directory:
            test(Path(directory))
    print('all tests passed')
