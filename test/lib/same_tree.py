"""same_tree.py A B: exit 0 iff every .py file under A exists under B with identical bytes, and vice versa."""
import hashlib
import sys
from pathlib import Path


def digests(root: Path) -> dict[str, str]:
    return {
        str(p.relative_to(root)): hashlib.sha256(p.read_bytes()).hexdigest()
        for p in root.rglob("*.py")
        if "__pycache__" not in p.parts
    }


a, b = (digests(Path(x)) for x in sys.argv[1:3])
if not a:
    sys.exit(f"same_tree: no .py files under {sys.argv[1]}")
diff = sorted(k for k in a.keys() | b.keys() if a.get(k) != b.get(k))
for k in diff:
    print(f"same_tree: differs: {k}", file=sys.stderr)
print(f"same_tree: {len(a)} .py files compared, {len(diff)} differ", file=sys.stderr)
sys.exit(1 if diff else 0)
