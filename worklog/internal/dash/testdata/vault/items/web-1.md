---
state: WAITING
kind: issue
title: Refused by the reviewer
repo: acme/web
ref: acme/web#1
tier: complex-implementation
summary: "review before publishing: review: main.go:12: the lock is never released"
model: opus
ws: /ws/web-1
pane: w1/p1
phase: refused
stage: publish
gate: review
review_round: 2
recommendations:
  - {round: 1, class: blocking, file: main.go, line: 3, text: name the constant, answer: done}
  - {round: 2, class: blocking, file: main.go, line: 12, text: the lock is never released}
  - {round: 2, class: advice, file: util.go, line: 7, text: this could be shorter}
waiting_since: "2026-12-20 07:00:00"
created: 2026-12-18
changed: 2026-12-20
---

Free notes on the run.

	- an indented point
