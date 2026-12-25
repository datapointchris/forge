#!/usr/bin/env python3
# /// script
# requires-python = ">=3.13"
# dependencies = ["tomlkit"]
# ///
"""Merge the standard [tool.*] sections into a repo's pyproject.toml.

The standard owns exactly the keys it writes, and records them under
`[tool.forge] managed`. That record is what makes retraction possible: a key
dropped from the template is removed from every repo, because the record proves
forge put it there. A key absent from the record belongs to the project and is
never deleted.

The record authorizes adoption on the same terms. A key the project already
sets, to a value the standard disagrees with, and which the record does not
claim, is a conflict: the standard is reported and the project's value stays.
Adoption and deletion ask one question between them — did forge write this? —
so neither needs to know what any individual key means.

Forcing a key regardless is what makes a file contradict itself. The value the
project chose is inverted, the comment above it survives arguing for the old
one, and the file then asserts two things of which one is false. Nothing here
can detect that prose, so not writing the value is the only thing that keeps it
true. Once the record claims a key the hazard is gone, because the record is
proof forge chose the value that is sitting there.

Ownership is recorded per key, never declared per section. Owning a section
and setting a floor under one are different jobs, and a single verb doing both
deleted config three times: a repo's ruff `exclude`, then a FastAPI repo's
bugbear exemptions, its pydantic mypy plugin and an alembic per-file-ignore.
Ownership recorded per key cannot express that mistake.

Paths are recorded as arrays rather than dotted strings because a segment can
itself contain a dot (`per-file-ignores."__init__.py"`). This is the record
that authorizes deletion; it does not get to depend on quoting being right.

A pinned dependency is the one thing owned outside `[tool]`. `--pin ruff==0.12.5`
holds that package at the toolchain's version in every dependency group and
every optional extra that names it, and adds it to `[dependency-groups] dev`
where none does. It is recorded by name under `[tool.forge] pinned`, and every
other element of those lists stays the project's, in its order. A pin is owned
outright rather than gated like a key, because the pre-commit hook already runs
that version at every commit: a dev spec that differs is a second answer to a
question CI settles, never a choice with a comment arguing for it.

A comment is the project's, with one exception: a block in the words the
template puts above one of its tables, or in words an earlier template put
there. Only forge wrote those exact lines, so the sync owns them. It moves each
one directly above its table, in the template's current words. tomlkit keeps a
comment above a header as the tail of the table before it, so when a sync that
replaced whole sections moved a table, the comment stayed behind. A repo whose
file holds none of those lines gets no comment written.

Usage: merge_pyproject_tools.py [--check] [--pin NAME==VERSION ...] <standard.toml> <target-pyproject.toml>

stdout is one JSON object, and forge's pyproject die is its reader:

    {"status": "would-update",
     "conflicts": [{"key": "mypy.check_untyped_defs", "project": "false", "standard": "true"}],
     "retracted": ["ruff.lint.select"],
     "patch": "--- pyproject.toml (current)\\n+++ ..."}

`status` is `current`, `updated`, or `would-update` under --check. `key` is the
path as TOML spells a dotted key, and each value is spelled as TOML spells it
inline. `patch` is the unified diff under --check, and empty otherwise. The die
decodes the object refusing any field it does not know, so a field added here
lands in the die in the same change.

`current` and a conflict list appear together when the only thing to say about a
repo is a key it disagrees on. Nothing would be written there, and something is
still wrong, so the status alone cannot carry it.
"""

import difflib
import json
import re
import sys
from pathlib import Path

import tomlkit
from tomlkit.items import Item

MANAGED_TABLE = 'forge'
MANAGED_KEY = 'managed'
PINNED_KEY = 'pinned'

# PEP 508 as far as a pin needs it: the name, any extras, the version spec, and
# an environment marker after the semicolon.
REQUIREMENT = re.compile(r'^\s*(?P<name>[A-Za-z0-9][A-Za-z0-9._-]*)\s*(?P<extras>\[[^\]]*\])?(?P<spec>[^;]*?)\s*(?:;\s*(?P<marker>.*?))?\s*$')

# Folding UNREADABLE into MISSING lets adoption write a table over the project.
MISSING = 'missing'
PRESENT = 'present'
UNREADABLE = 'unreadable'

MANAGED_COMMENT_LINES = [
    'Keys the shared toolchain standard owns, written by its generator.',
    'Dropping one from the template removes it here on the next sync; a key absent',
    'from this list belongs to the project and is never touched. Do not hand-edit.',
]

PINNED_COMMENT_LINES = [
    'Dependencies held at the version the pre-commit hook runs, in every group',
    'and extra that names them, so a local run and CI cannot disagree.',
]

# Each comment block an earlier template put directly above one of its tables,
# keyed by the table's path under [tool]. The template's current block for each
# table is read from the template itself.
RETIRED_TABLE_COMMENTS = {
    ('pyright',): [
        [
            '# `standard` replaces the per-rule opt-outs repos used to accumulate; basedpyright',
            '# defaults to `recommended`, which turns every one of them back on. Named',
            '# `pyright` so both basedpyright and Pylance read it.',
        ],
    ],
}


def flatten(table, prefix=()):
    """Map every leaf path in a table to its value, depth-first."""
    leaves = {}
    for key, value in table.items():
        path = prefix + (key,)
        if isinstance(value, dict):
            leaves.update(flatten(value, path))
        else:
            leaves[path] = value
    return leaves


def read_managed_paths(tool):
    """The key paths the standard wrote on the last sync, empty on first run."""
    if MANAGED_TABLE not in tool:
        return []
    return [tuple(path) for path in tool[MANAGED_TABLE].get(MANAGED_KEY, [])]


def write_managed_paths(tool, paths, pinned=()):
    """Rebuild the record table from scratch — it is forge's in its entirety.

    Rebuilding rather than patching is what keeps a resync byte-identical: the
    trailing newline the table needs to not abut the next header would otherwise
    accumulate one per run, and the die's SKIP status depends on idempotence.
    """
    record = tomlkit.array().multiline(True)
    for path in paths:
        record.append(list(path))

    table = tomlkit.table()
    for line in MANAGED_COMMENT_LINES:
        table.add(tomlkit.comment(line))
    table[MANAGED_KEY] = record
    if pinned:
        for line in PINNED_COMMENT_LINES:
            table.add(tomlkit.comment(line))
        table[PINNED_KEY] = sorted(pinned)
    table.add(tomlkit.nl())

    if MANAGED_TABLE in tool:
        del tool[MANAGED_TABLE]
    tool[MANAGED_TABLE] = table


def read_path(tool, path):
    """The value at a leaf path, and what kind of answer that is.

    Three answers rather than two, because absence and illegibility are
    different and only one of them is safe to write over:

        MISSING     nothing sets it — adoption may write
        PRESENT     the project sets it — the value decides what happens
        UNREADABLE  a segment on the way is not a table, so the leaf cannot be
                    reached; the returned value is whatever blocks it

    A falsy value is PRESENT, which is why the answer is a word rather than a
    `None` the caller has to interpret. A key set to `false` is exactly the
    case this distinction exists for.
    """
    table = tool
    for key in path[:-1]:
        if key not in table:
            return None, MISSING
        if not isinstance(table[key], dict):
            return table[key], UNREADABLE
        table = table[key]
    if path[-1] not in table:
        return None, MISSING
    return table[path[-1]], PRESENT


def plain(value):
    """A tomlkit item as the Python value it wraps.

    Most comparisons would survive without this: an Array is a `list` subclass,
    a String is a `str` subclass, and `Container.__getitem__` hands back a bare
    `bool` for a boolean rather than an item at all. Normalizing anyway keeps
    the comparison from depending on which of those tomlkit chooses to do.
    """
    return value.unwrap() if isinstance(value, Item) else value


def set_path(tool, path, value):
    """Write a leaf, creating the tables on the way. Returns the tables it created."""
    created = []
    table = tool
    for key in path[:-1]:
        if key not in table or not isinstance(table[key], dict):
            table[key] = tomlkit.table()
            created.append(table[key])
        table = table[key]
    table[path[-1]] = value
    return created


def separate_created_tables(created):
    """End each created table that renders last in its block with a blank line.

    tomlkit inserts a new table where its parent's block sits, which is usually
    mid-file, and gives it no trailing whitespace. Its last key then abuts the
    next header. A table holding a sub-table is left alone: tomlkit already
    separates a body from its sub-table's header, and the sub-table is the one
    rendered last.

    Only tables this sync created are touched, so a resync leaves the file alone.
    """
    for table in created:
        if not any(isinstance(value, dict) for value in table.values()):
            table.add(tomlkit.nl())


def delete_path(tool, path):
    """Remove a leaf, then any table the removal left empty. False if absent."""
    tables = [tool]
    for key in path[:-1]:
        parent = tables[-1]
        if key not in parent or not isinstance(parent[key], dict):
            return False
        tables.append(parent[key])

    if path[-1] not in tables[-1]:
        return False
    del tables[-1][path[-1]]

    for depth in range(len(tables) - 1, 0, -1):
        if tables[depth]:
            break
        del tables[depth - 1][path[depth - 1]]
    return True


def canonical_name(name):
    """A distribution name as PEP 503 compares it."""
    return re.sub(r'[-_.]+', '-', name).lower()


def dependency_lists(document):
    """Every list a repo keeps development dependencies in.

    Each dependency group and each optional extra, because a repo names ruff in
    whichever it adopted first. A pin applied to `dev` alone would leave a `lint`
    group's floor resolving against it. `[project] dependencies` is not one of
    them: a runtime dependency on a linter is a product decision.
    """
    lists = []
    groups = document.get('dependency-groups')
    if isinstance(groups, dict):
        lists.extend(value for value in groups.values() if isinstance(value, list))
    project = document.get('project')
    extras = project.get('optional-dependencies') if isinstance(project, dict) else None
    if isinstance(extras, dict):
        lists.extend(value for value in extras.values() if isinstance(value, list))
    return lists


def pin_dependencies(document, pins):
    """Hold each pinned package at its version wherever a dependency list names it.

    `pins` maps a name to a version. An entry keeps its extras and marker and
    loses only its version spec. A package no list names is added to
    `[dependency-groups] dev`. An entry already spelled as wanted is not
    reassigned, which keeps a resync byte-identical.
    """
    for name, version in pins.items():
        found = False
        for entries in dependency_lists(document):
            for index, entry in enumerate(entries):
                if not isinstance(entry, str):
                    continue
                match = REQUIREMENT.match(entry)
                if not match or canonical_name(match['name']) != canonical_name(name):
                    continue
                found = True
                wanted = f'{name}{match["extras"] or ""}=={version}'
                if match['marker']:
                    wanted += f'; {match["marker"]}'
                if str(entry) != wanted:
                    entries[index] = wanted
        if not found:
            if 'dependency-groups' not in document:
                document['dependency-groups'] = tomlkit.table()
            groups = document['dependency-groups']
            if 'dev' not in groups:
                groups['dev'] = tomlkit.array()
            groups['dev'].append(f'{name}=={version}')


def workspace_testpaths(document):
    """`<member>/tests` for each member of a virtual uv workspace as `members` spells it, or None.

    A virtual workspace keeps its tests under each member, where the template's `tests` finds none,
    and its root environment holds every member. A root that declares a `[project]` syncs only
    itself, so its run keeps the template's paths and each member's suite runs from the member.
    pytest globs each entry, so a member with no tests is skipped and a pattern member expands. A
    `*/tests` glob in the template would also collect the nested suites a flat repo keeps out of
    its root run.
    """
    tool = document.get('tool')
    uv = tool.get('uv') if isinstance(tool, dict) else None
    workspace = uv.get('workspace') if isinstance(uv, dict) else None
    members = workspace.get('members') if isinstance(workspace, dict) else None
    if not members or 'project' in document:
        return None
    return [f'{str(member).rstrip("/")}/tests' for member in members]


def parse_pin(text):
    """`NAME==VERSION` as a (name, version) pair, or a refusal naming it."""
    name, separator, version = text.partition('==')
    if not separator or not name or not version:
        raise ValueError(f'--pin {text!r} is not NAME==VERSION')
    return name, version


def apply_standard(standard_tool, target_tool, pinned=()):
    """Adopt the keys forge may write, retract the ones the standard dropped.

    Deletion is scoped to the recorded paths by construction, which is the whole
    guarantee: a project's own keys are unreachable from here. Adoption is
    scoped the same way, so a value the project chose is unreachable too.

    Each key the standard names is in one of five states:

        absent from the target        adopt it, and record it
        recorded                      forge wrote it, so the template wins
        set, unrecorded, same value   record it; the file does not change
        set, unrecorded, differs      a conflict — report it, write nothing
        unreachable                   a conflict — a segment is not a table

    The third state is what lets a repo converge. Agreement is not a conflict,
    and refusing to record it would leave the key outside the standard forever.

    The fifth is the same guarantee reached by a different door. Reading an
    unreachable path as absent would have adoption replace the segment that
    blocks it, which destroys the value sitting there and reports nothing.
    """
    managed = flatten(standard_tool)
    recorded = read_managed_paths(target_tool)

    retracted = []
    for path in recorded:
        if path not in managed and delete_path(target_tool, path):
            retracted.append(path)

    claimed = set(recorded)
    adopted = {}
    conflicts = []
    created = []
    for path, value in managed.items():
        existing, answer = read_path(target_tool, path)
        if answer == UNREADABLE:
            conflicts.append((path, plain(existing), plain(value)))
            continue
        if answer == PRESENT and path not in claimed and plain(existing) != plain(value):
            conflicts.append((path, plain(existing), plain(value)))
            continue
        # Writing an equal value back would re-render the item and can move the
        # trivia attached to it, which turns an agreeing repo into a diff.
        if answer == MISSING or plain(existing) != plain(value):
            created.extend(set_path(target_tool, path, value))
        adopted[path] = value

    separate_created_tables(created)
    write_managed_paths(target_tool, adopted, pinned)
    return retracted, conflicts


def format_path(path):
    """A recorded path spelled as TOML spells a dotted key.

    tomlkit owns the quoting, so a segment holding a dot and the empty key both
    come back as a key a reader could paste into the file.
    """
    return tomlkit.key(list(path)).as_string()


def format_value(value):
    """A value spelled as TOML spells it inline, so a conflict reads like the file.

    tomlkit owns the spelling. Hand-writing it gets a string holding a quote or
    a tab wrong. Tables are written inline at every depth, including the tables
    inside an array, because TOML's block forms span lines and print an array of
    tables as its members' bodies alone.

    Never truncated. A conflict on a long list is where a reader most needs to
    see which entries differ.
    """
    return tomlkit.item(inline(value)).as_string()


def inline(value):
    """The value rebuilt from inline tables and arrays, so it renders on one line."""
    if isinstance(value, dict):
        table = tomlkit.inline_table()
        for key, member in value.items():
            table[key] = inline(member)
        return table
    if isinstance(value, list):
        array = tomlkit.array()
        array.extend(inline(member) for member in value)
        return array
    return value


def comment_above(lines, header):
    """The comment lines directly above a header line, empty where it has none or is absent."""
    if header not in lines:
        return []
    end = lines.index(header)
    start = end
    while start > 0 and lines[start - 1].startswith('#'):
        start -= 1
    return lines[start:end]


def find_block(lines, block):
    """The index where `block` starts as consecutive whole lines, or None."""
    for start in range(len(lines) - len(block) + 1):
        if lines[start : start + len(block)] == block:
            return start
    return None


def move_forge_comments_above_their_tables(text, template_text):
    """Put each table's forge-written comment directly above the table, in the template's words.

    A block is forge's when it matches, line for line, the comment the template
    puts above the table or one in RETIRED_TABLE_COMMENTS. Each one is taken out
    wherever it sits, with one of the blank lines around it, and the template's
    block goes directly above the table's header. Where the file holds none, it
    is left as it is.
    """
    lines = text.split('\n')
    template_lines = template_text.split('\n')
    for path, retired in RETIRED_TABLE_COMMENTS.items():
        header = f'[tool.{format_path(path)}]'
        current = comment_above(template_lines, header)
        found = False
        for block in [current, *retired]:
            if not block:
                continue
            while (start := find_block(lines, block)) is not None:
                end = start + len(block)
                if 0 < start and end < len(lines) and lines[start - 1] == '' and lines[end] == '':
                    end += 1
                del lines[start:end]
                found = True
        if found and current and header in lines:
            at = lines.index(header)
            lines[at:at] = current
    return '\n'.join(lines)


def main(argv):
    usage = f'usage: {sys.argv[0]} [--check] [--pin NAME==VERSION ...] <standard.toml> <target.toml>'
    check = False
    pins = {}
    positional = []
    arguments = iter(argv)
    for arg in arguments:
        if arg == '--check':
            check = True
        elif arg == '--pin':
            text = next(arguments, '')
            try:
                name, version = parse_pin(text)
            except ValueError as error:
                print(error, file=sys.stderr)
                return 1
            pins[name] = version
        else:
            positional.append(arg)

    if len(positional) != 2:
        print(usage, file=sys.stderr)
        return 1

    standard_file, target_file = Path(positional[0]), Path(positional[1])
    original = target_file.read_text()

    standard_text = standard_file.read_text()
    standard = tomlkit.parse(standard_text)
    target = tomlkit.parse(original)

    if 'tool' not in standard:
        print(f'no [tool] section in {standard_file}', file=sys.stderr)
        return 1

    if 'tool' not in target:
        target['tool'] = tomlkit.table()

    ini_options = standard['tool'].get('pytest', {}).get('ini_options', {})
    testpaths = workspace_testpaths(target)
    if 'testpaths' in ini_options and testpaths is not None:
        ini_options['testpaths'] = testpaths

    retracted, conflicts = apply_standard(standard['tool'], target['tool'], list(pins))
    pin_dependencies(target, pins)

    # The record table carries a trailing blank line so it does not abut the next
    # header. When it lands at EOF there is no next header, and end-of-file-fixer
    # strips the blank on commit — leaving the sync and the hook to undo each
    # other on every run. Normalizing here settles it in the sync's favor.
    merged = move_forge_comments_above_their_tables(tomlkit.dumps(target), standard_text).rstrip('\n') + '\n'

    changed = merged != original
    patch = ''
    if changed and check:
        patch = ''.join(
            difflib.unified_diff(
                original.splitlines(keepends=True),
                merged.splitlines(keepends=True),
                fromfile=f'{target_file} (current)',
                tofile=f'{target_file} (synced)',
            )
        )
    elif changed:
        target_file.write_text(merged)

    # Conflicts are reported whether or not anything else moved. A repo whose
    # only finding is a key it disagrees on writes nothing, and saying `current`
    # and stopping there would report it converged.
    report = {
        'status': ('would-update' if check else 'updated') if changed else 'current',
        'conflicts': [
            {'key': format_path(path), 'project': format_value(project), 'standard': format_value(wanted)}
            for path, project, wanted in conflicts
        ],
        'retracted': [format_path(path) for path in retracted],
        'patch': patch,
    }
    print(json.dumps(report))
    return 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
