"""Count the words and lines of a text file and list the most frequent words."""

import re
import sys
from collections import Counter

WORD = re.compile(r"[A-Za-z']+")


def stats(text):
    """Return (lines, words, Counter of lower-cased words)."""
    words = [w.lower() for w in WORD.findall(text)]
    return len(text.splitlines()), len(words), Counter(words)


def main(argv):
    if len(argv) != 2:
        print("usage: textstats.py FILE", file=sys.stderr)
        return 2
    with open(argv[1], encoding="utf-8") as f:
        lines, words, freq = stats(f.read())
    print(f"{lines} lines, {words} words")
    for word, n in freq.most_common(5):
        print(f"{n:4} {word}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
