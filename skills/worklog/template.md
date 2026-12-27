# Note template

The skeleton of a day's journal ([ADR 0021](../../docs/adr/0021-work-items-are-records-and-the-day-is-a-journal.md)). Fill in the `<angle brackets>`. `<icon>` is one of the status icons in SKILL.md.
The journal says what the day was: its status line, its objectives, the views of its own records (*Landed*, *Opened*, *Still moving*; only with the `obsidian` surface on) and its Parts, which link the records they concern. It holds no *Next*, no buckets and no
carry-over: a work item is a record, `items/<id>.md`, and what is open is on the dashboard (`worklog dashboard`). `day_open` (or today's first journal write) starts each day's journal with the
previous one's unmet objectives only, and the three views, which nobody fills in: each reads the records by the note's `date`. The status line may name the phase after the time: `**<HH:MM> UTC, <phase>:**`.

````markdown
---
date: <YYYY-MM-DD>
previous: "[[<previous date>]]"
projects:
  - <owner/repo>
tags:
  - worklog
---

# Worklog — <YYYY-MM-DD>

**<HH:MM> UTC:** <one line: where the day stands>

## Objectives

| Objective | Done when | Progress |
|---|---|---|
| <objective> (<repo>) | <checkable condition> | <icon> <2/3 decisions · stack in review · missed: reason> |

## Landed

![[Work items.base#Landed]]

## Opened

![[Work items.base#Opened]]

## Still moving

![[Work items.base#Still moving]]

## <icon> <owner/repo>

### <icon> Part 1 — <Human session | Agent batch | Land>: <title>, <running / done>

<one line per record with its link · or a Ticket | PR | Outcome table · or the merge and its post-merge ops>
````

A day with no Part yet has no project section: the first `part_write` for a project writes its section and lists the project in the front matter.
