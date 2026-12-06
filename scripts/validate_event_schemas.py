#!/usr/bin/env python3
"""Validates contracts/events: every schema is a valid Draft 2020-12 schema,
every example validates against its schema, and invalid samples are rejected.
Requires: pip install jsonschema"""
import json
import pathlib
import sys

from jsonschema import Draft202012Validator, FormatChecker
from referencing import Registry, Resource

root = pathlib.Path(__file__).resolve().parent.parent / "contracts" / "events"
schemas = {p.name: json.loads(p.read_text()) for p in root.glob("*.json")}
registry = Registry().with_resources(
    (s["$id"], Resource.from_contents(s)) for s in schemas.values()
)

errors = 0
for name, schema in sorted(schemas.items()):
    Draft202012Validator.check_schema(schema)

for example in sorted((root / "examples").glob("*.json")):
    schema = schemas.get(example.name)
    if schema is None:
        print(f"✘ {example.name}: no schema with the same name")
        errors += 1
        continue
    v = Draft202012Validator(schema, registry=registry, format_checker=FormatChecker())
    doc = json.loads(example.read_text())
    problems = list(v.iter_errors(doc))
    if problems:
        errors += 1
        for p in problems:
            print(f"✘ {example.name}: {'/'.join(map(str, p.path))}: {p.message}")
        continue
    # Negative checks: float amounts and unknown payload fields must be rejected.
    bad = json.loads(example.read_text())
    bad["payload"]["unexpected_field"] = 1
    if v.is_valid(bad):
        print(f"✘ {example.name}: unknown payload field accepted")
        errors += 1
    for key, val in doc["payload"].items():
        if isinstance(val, dict) and "amount" in val:
            bad = json.loads(example.read_text())
            bad["payload"][key]["amount"] = 12.5
            if v.is_valid(bad):
                print(f"✘ {example.name}: float amount accepted in {key}")
                errors += 1
    print(f"✔ {example.name}")

event_schemas = [n for n in schemas if n.endswith(".v1.json")]
examples = {p.name for p in (root / "examples").glob("*.json")}
for n in event_schemas:
    if n not in examples:
        print(f"✘ {n}: missing example")
        errors += 1

print(f"{len(event_schemas)} event schemas, {len(examples)} examples, {errors} error(s)")
sys.exit(1 if errors else 0)
