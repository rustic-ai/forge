"""Reads agent classes for forge app pack.

Usage: introspect.py <output.json> <class>... [--plugins <plugin class>...]

For each qualified class name given, imports the class and writes to the
output file, as one JSON object keyed by class name: the class's AgentRegistry entry (the
catalog fields) and, per dependency key, every scope a processor uses it at
and its required type. Each plugin class (a class an agent's properties name
in "kind") is written under "plugin:<class>": its JSON schema and its default
depends_on. Keys are de-duplicated in the registry entry, first
wins, so the scopes are read from each processor's depends_on instead. A
class's rustic_effects, when it declares any, is written under "effects".

The result goes to a file, not stdout, so a module that prints while it is
imported can't corrupt it.
"""

import importlib
import inspect
import json
import sys


def scope_of(dep):
    if getattr(dep, "org_level", False):
        return "org"
    if getattr(dep, "guild_level", False):
        return "guild"
    return "agent"


def read_class(qcn):
    from rustic_ai.core.guild.metaprog.agent_annotations import AgentAnnotations
    from rustic_ai.core.guild.metaprog.agent_registry import AgentRegistry

    module_name, _, class_name = qcn.rpartition(".")
    module = importlib.import_module(module_name)
    cls = getattr(module, class_name)
    entry = AgentRegistry.get_agent(qcn)
    if entry is None:
        raise RuntimeError(f"{qcn} is not a registered agent class")

    deps = []
    for _, member in inspect.getmembers(cls, predicate=inspect.isfunction):
        annotations = getattr(member, "__annotations__", {}) or {}
        deps.extend(annotations.get(AgentAnnotations.DEPENDS_ON, []) or [])
    class_annotations = getattr(cls, "__annotations__", {}) or {}
    deps.extend(class_annotations.get(AgentAnnotations.DEPENDS_ON, []) or [])
    for dep in entry.agent_dependencies:
        deps.append(dep)

    needs = {}
    for dep in deps:
        need = needs.setdefault(dep.dependency_key, {"scopes": [], "type": None})
        scope = scope_of(dep)
        if scope not in need["scopes"]:
            need["scopes"].append(scope)
        required = getattr(dep, "required_type", None)
        if required and not need["type"]:
            need["type"] = required
    for need in needs.values():
        need["scopes"].sort()
    out = {"entry": entry.model_dump(mode="json"), "needs": needs}
    # What the class does outside the chat window (effect-consent.md), as it
    # declares in rustic_effects. Pack validates and copies it to the entry.
    effects = getattr(cls, "rustic_effects", None)
    if effects is not None:
        out["effects"] = json.loads(json.dumps(list(effects), default=str))
    return out


def read_plugin(qcn):
    module_name, _, class_name = qcn.rpartition(".")
    cls = getattr(importlib.import_module(module_name), class_name)
    schema = cls.model_json_schema() if hasattr(cls, "model_json_schema") else None
    depends_on = []
    field = (getattr(cls, "model_fields", None) or {}).get("depends_on")
    if field is not None:
        depends_on = list(field.get_default(call_default_factory=True) or [])
    return {"plugin_schema": schema, "plugin_depends_on": depends_on}


def main(output, args):
    classes, plugins = args, []
    if "--plugins" in args:
        at = args.index("--plugins")
        classes, plugins = args[:at], args[at + 1 :]
    out = {}
    for qcn in classes:
        try:
            out[qcn] = read_class(qcn)
        except Exception as exc:  # reported per class
            out[qcn] = {"error": f"{type(exc).__name__}: {exc}"}
    for qcn in plugins:
        try:
            out[f"plugin:{qcn}"] = read_plugin(qcn)
        except Exception as exc:  # a plugin that can't be read is not checked
            out[f"plugin:{qcn}"] = {"error": f"{type(exc).__name__}: {exc}"}
    with open(output, "w", encoding="utf-8") as handle:
        json.dump(out, handle)


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2:])
