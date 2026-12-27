#!/usr/bin/env python3
"""pystats: Python analogue of the Go astcheck tool.

Reports per-function cyclomatic complexity, cognitive complexity, parameter
count, and nesting depth for every Python file under a directory, plus
unused imports per file. Prints a human summary and, with -json, machine
readable output.

Usage:
  pystats [-dir PATH] [-shallow] [-json] [-max-complexity N]
"""

from __future__ import annotations

import argparse
import ast
import json
import sys
from dataclasses import dataclass, field
from pathlib import Path


@dataclass
class FuncMetric:
    name: str
    line: int
    cyclomatic: int = 1
    cognitive: int = 0
    params: int = 0
    depth: int = 0
    branches: list[str] = field(default_factory=list)


@dataclass
class FileMetric:
    path: str
    funcs: list[FuncMetric] = field(default_factory=list)
    unused_imports: list[str] = field(default_factory=list)
    lines: int = 0


class FuncVisitor(ast.NodeVisitor):
    """Collect per-function complexity metrics inside one function body."""

    def __init__(self, func: ast.FunctionDef | ast.AsyncFunctionDef) -> None:
        self.func = func
        self.metric = FuncMetric(name=func.name, line=func.lineno)
        args = func.args
        self.metric.params = len(args.args) + len(args.posonlyargs) + len(args.kwonlyargs)
        if args.vararg:
            self.metric.params += 1
        if args.kwarg:
            self.metric.params += 1

    def _branch(self, kind: str) -> None:
        self.metric.cyclomatic += 1
        self.metric.cognitive += 1 + self.metric.depth
        self.metric.branches.append(kind)

    def visit_If(self, node: ast.If) -> None:
        self._branch("if")
        self.generic_visit(node)

    def visit_For(self, node: ast.For) -> None:
        self._branch("for")
        self.generic_visit(node)

    def visit_AsyncFor(self, node: ast.AsyncFor) -> None:
        self._branch("for")
        self.generic_visit(node)

    def visit_While(self, node: ast.While) -> None:
        self._branch("while")
        self.generic_visit(node)

    def visit_ExceptHandler(self, node: ast.ExceptHandler) -> None:
        self._branch("except")
        self.generic_visit(node)

    def visit_BoolOp(self, node: ast.BoolOp) -> None:
        # Each extra operand is one more branch.
        self.metric.cyclomatic += len(node.values) - 1
        self.generic_visit(node)

    def visit_IfExp(self, node: ast.IfExp) -> None:
        self._branch("ternary")
        self.generic_visit(node)

    def visit_Assert(self, node: ast.Assert) -> None:
        self._branch("assert")
        self.generic_visit(node)

    def visit_Match(self, node: ast.Match) -> None:
        self.metric.cyclomatic += len(node.cases)
        self.generic_visit(node)

    def visit_FunctionDef(self, node: ast.FunctionDef) -> None:
        self.metric.depth += 1
        self.generic_visit(node)
        self.metric.depth -= 1

    visit_AsyncFunctionDef = visit_FunctionDef

    def visit_ClassDef(self, node: ast.ClassDef) -> None:
        self.metric.depth += 1
        self.generic_visit(node)
        self.metric.depth -= 1

    def generic_visit(self, node: ast.AST) -> None:
        # Track nesting depth for cognitive weighting without recursing into
        # nested functions (they get their own metric).
        for child in ast.iter_child_nodes(node):
            if isinstance(child, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
                continue
            self.metric.depth = max(self.metric.depth, getattr(self, "_depth_of", lambda n: 0)(child))
        super().generic_visit(node)


class FileVisitor(ast.NodeVisitor):
    """Walk a module, metrics every function and collecting used names."""

    def __init__(self) -> None:
        self.funcs: list[FuncMetric] = []
        self.used: set[str] = set()
        self.imports: list[tuple[str, int]] = []

    def visit_FunctionDef(self, node: ast.FunctionDef | ast.AsyncFunctionDef) -> None:
        visitor = FuncVisitor(node)
        visitor.visit(node)
        self.funcs.append(visitor.metric)

    def visit_Import(self, node: ast.Import) -> None:
        for alias in node.names:
            name = alias.asname or alias.name.split(".")[0]
            self.imports.append((name, node.lineno))
            self.used.add(name)

    def visit_ImportFrom(self, node: ast.ImportFrom) -> None:
        for alias in node.names:
            if alias.name == "*":
                continue
            name = alias.asname or alias.name
            self.imports.append((name, node.lineno))
            self.used.add(name)

    def visit_Name(self, node: ast.Name) -> None:
        self.used.add(node.id)

    def visit_Attribute(self, node: ast.Attribute) -> None:
        self.generic_visit(node)


def analyze_file(path: Path) -> FileMetric:
    source = path.read_text(errors="replace")
    tree = ast.parse(source)
    visitor = FileVisitor()
    visitor.visit(tree)
    metric = FileMetric(path=str(path), funcs=visitor.funcs, lines=source.count("\n") + 1)
    metric.unused_imports = [name for name, _ in visitor.imports if name not in visitor.used]
    return metric


def main() -> int:
    parser = argparse.ArgumentParser(description="Python complexity and hygiene stats")
    parser.add_argument("-dir", default=".", help="directory to analyze recursively")
    parser.add_argument("-shallow", action="store_true", help="only files directly in -dir")
    parser.add_argument("-json", action="store_true", help="emit machine readable JSON")
    parser.add_argument("-max-complexity", type=int, default=10, help="cyclomatic ceiling to flag")
    args = parser.parse_args()

    root = Path(args.dir)
    pattern = "*.py" if args.shallow else "**/*.py"
    skip = {".venv", "venv", "__pycache__", ".git", "node_modules", "build", "dist"}
    files = sorted(p for p in root.glob(pattern) if not skip & set(p.parts))

    results: list[FileMetric] = []
    for path in files:
        try:
            results.append(analyze_file(path))
        except SyntaxError as exc:
            print(f"{path}: syntax error: {exc}", file=sys.stderr)

    worst: FuncMetric | None = None
    total_funcs = 0
    total_cyclo = 0
    violations: list[str] = []
    for metric in results:
        total_funcs += len(metric.funcs)
        for func in metric.funcs:
            total_cyclo += func.cyclomatic
            if worst is None or func.cyclomatic > worst.cyclomatic:
                worst = func
            if func.cyclomatic > args.max_complexity:
                violations.append(
                    f"{metric.path}:{func.line} {func.name} cyclomatic={func.cyclomatic}"
                )

    if args.json:
        payload = {
            "files": len(results),
            "functions": total_funcs,
            "total_cyclomatic": total_cyclo,
            "worst": worst.__dict__ if worst else None,
            "violations": violations,
            "per_file": [
                {
                    "path": m.path,
                    "lines": m.lines,
                    "functions": len(m.funcs),
                    "unused_imports": m.unused_imports,
                }
                for m in results
            ],
        }
        print(json.dumps(payload, indent=2))
    else:
        print(f"files={len(results)} functions={total_funcs} total_cyclomatic={total_cyclo}")
        if worst:
            print(f"worst: {worst.name} cyclomatic={worst.cyclomatic} at line {worst.line}")
        for violation in violations:
            print(f"VIOLATION {violation}")
        for metric in results:
            if metric.unused_imports:
                print(f"unused imports {metric.path}: {', '.join(metric.unused_imports)}")

    return 1 if violations else 0


if __name__ == "__main__":
    raise SystemExit(main())