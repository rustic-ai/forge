"""Reads agent classes for forge app pack.

Usage: introspect.py <output.json> <class>...

For each qualified class name given, imports the class and writes to the
output file, as one JSON object keyed by class name: the class's AgentRegistry entry (the
catalog fields) and, per dependency key, every scope a processor uses it at
and its required type. Keys are de-duplicated in the registry entry, first
wins, so the scopes are read from each processor's depends_on instead.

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
    return {"entry": entry.model_dump(mode="json"), "needs": needs}


def main(output, classes):
    out = {}
    for qcn in classes:
        try:
            out[qcn] = read_class(qcn)
        except Exception as exc:  # reported per class
            out[qcn] = {"error": f"{type(exc).__name__}: {exc}"}
    with open(output, "w", encoding="utf-8") as handle:
        json.dump(out, handle)


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2:])
