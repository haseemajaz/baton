# Backlog

## Needs decision
- [ ] D-3 Print JSON by default, or plain text? p2 #design
  Context: textstats prints plain text today. A script that reads the output would prefer JSON; a person at a terminal would not.
  Options: (a) keep plain text and add a --json flag; (b) print JSON by default and add --text.
  Recommendation: (a), nothing changes for people who already use it.

## Ready
- [ ] T-4 Add a --top N flag for the number of words listed p2 #feature @owner size:s
- [ ] T-5 Words with an apostrophe are split wrongly in curly quotes p3 #bug size:s

## In progress
- [ ] T-6 Write a short usage section in README.md p3 #docs @owner

## In review

## Blocked
- [ ] T-7 Read from standard input when no file is given p3 #feature @agent size:s  Blocked: waits for D-3, the output format decides how the result is printed

## Done
- [x] D-2 Which language for the first version? Decision: Python, it needs no build step (2026-12-18)
- [x] T-1 Count words and lines p2 #feature size:s  Evidence: `python3 -m unittest` passes (2 tests)
- [x] T-2 Add a unit test for an empty file p3 #quality size:s  Evidence: test_empty in test_textstats.py
