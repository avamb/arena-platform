"""Compare subscription translations with their English templates."""

import argparse
from collections import Counter
from pathlib import Path
import re
import sys


def tokens(path):
    source = path.read_text(encoding="utf-8")
    source = re.sub(r"{{/\*.*?\*/}}", "", source, flags=re.S)
    actions = re.findall(r"{{.*?}}", source, re.S)
    tags = re.findall(r"</?[a-zA-Z][\w:-]*", source)
    return Counter(actions + tags)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("prefix")
    args = parser.parse_args()
    kinds = sorted({p.stem.rsplit(".", 1)[0]
                    for p in args.directory.glob(args.prefix + "*.tmpl")})
    if not kinds:
        parser.error("no matching templates")
    failed = False
    for kind in kinds:
        reference = args.directory / f"{kind}.en.tmpl"
        if not reference.is_file():
            print(f"missing {reference}", file=sys.stderr)
            failed = True
            continue
        expected = tokens(reference)
        for locale in ("cs", "de", "es", "fr", "he", "ru"):
            path = args.directory / f"{kind}.{locale}.tmpl"
            if not path.is_file():
                print(f"missing {path}", file=sys.stderr)
                failed = True
                continue
            actual = tokens(path)
            if actual != expected:
                print(f"{path}: missing {expected - actual}, extra {actual - expected}",
                      file=sys.stderr)
                failed = True
    return int(failed)


if __name__ == "__main__":
    sys.exit(main())
