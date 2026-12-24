# The Memoire Great Book

*v0.8 edition — 2026-12-24.*

This is the human-readable manual of Memoire: one written book, one edition per
version, written for the reader who has never seen this system before (D174).
It explains what Memoire is for, how an event moves through it from a hook
firing to a line a model can read back, what custody of that event actually
means, how to run the service yourself, where it meets its sibling projects,
and what its command, HTTP, and MCP surfaces contain.

## What changed since the last edition

The 0.8 line changed how Memoire is developed, not what it is. Until 0.7 the
work happened in a private repository, and each release was a selection of files
copied out of it. Since 0.8.0 there is one public repository: the code, the
tests, the runbook, the design documents and this book are written there, and
its CI runs on every push. What stays private is a ledger with the record of
past decisions, captured data and the author's own deployment configuration.

The chapters keep the text of the 0.7 edition, corrected where the code has
moved since; their date lines say so.

### What the 0.7 edition had changed

The edition before that, v0.6, described a Memoire that derived memory: a model
read the captured record, proposed observations, a human reviewed them, and the
accepted ones were handed back to future sessions. On 2026-11-01 the operator
ruled that this is no longer Memoire's job (L0010, rulings R1 and R2). A
separate system, Hindsight, is now the memory layer that agents consult.
Memoire is the layer underneath it: it **captures** what happened, keeps every
byte in **custody**, is the **source of record** for Hindsight and for audit,
and answers a narrow question itself — *what exactly was said or run, and
when* — as a dated lookup over raw records. It holds no derived memory on its
default read surfaces. The derive and embed lanes that fed the old design were
retired from the deployment the same day.

The book is written to that scope. The derivation, review and embedding
machinery gets a short historical account in chapter 2, because the code and
the stored rows still exist and a reader will meet their traces; it is not
described as something the system does.

One thing is **stated direction, not behaviour**. L0010 authorizes an
experiment on whether the searchable copy of old raw records could shrink to a
recent window while the full record stays untouched. The experiment has not
run and no eviction exists. Chapters 3 and 4 are expected to get another pass
once it has.

## What this book is not

- It is not current state. "Where are we right now" lives in `VERSION` (the
  version and its goal) and the project tracker. This book is written
  prose and is never generated.
- It is not the rulebook. Agents follow `AGENTS.md`, the tracked contracts and
  the tests and gates in the code.
- It is not the audit trail. The decision ledgers are the raw custody of why
  things are the way they are. This book cites them by number — `D97`,
  `liaison:D281`, `L0010` — and never replaces them. They are not part of the
  public tree.

A note on citations, since you will see them everywhere. A bare `D<n>` is an
entry in Memoire's own decision journal; `L<nnnn>` is a short historical
architecture note; a cross-repository citation carries its prefix, as in
`liaison:D97`. Paths are relative to the repository root, and the documents this
book names by path are in the repository with it: `docs/RUNBOOK.md`, the design
documents under `docs/`, `docs/API-SURFACE.json`. Two things are named that you
cannot open: the decision ledgers, and the author's deployment tree (`cdk8s/`,
chapter 4). They live in the private ledger repository, and are named so that
you know they exist.

## Version, license and honesty notes

The version is in `VERSION`, and the line under it is the goal of that release:
for 0.8.0, one public repository with green public CI, the private ledger, and
service images built from a public commit. A release also ships as a tarball for
the standalone shape (`make dist`), with a checksum file and a bootstrap script.
Known gaps are in the project tracker, not in the tree. This edition describes
the tree as it stood on the date above.

Memoire is licensed MIT; the `LICENSE` file and per-file SPDX headers are in the
tree. Commits and tags published before 2026-12-22 stay under AGPL-3.0-only.

## Chapters

1. [Identity & the custody thesis](01-identity-and-the-custody-thesis.md) — the
   founding pain, what Memoire is now that Hindsight is the memory layer, and
   the three commitments the design is judged against: sovereignty,
   foreign-client read parity, capture-first.
2. [The life of a captured event](02-the-life-of-a-captured-event.md) — one
   event followed all the way through: capture, the queue, custody, the raw
   projection, the dated read, the hand-off to Hindsight — and a short account
   of the derivation lane that was retired.
3. [Custody & redaction](03-custody-and-redaction.md) — what total custody
   means, why deletion is a visibility act, redaction at the source, packs and
   encrypted mirrors, and what is honestly not solved yet.
4. [Operating the service](04-operating-the-service.md) — the two deployment
   shapes, the SQLite/PostgreSQL axis, tokens and scopes, the reference
   Kubernetes deployment, backups, and what to watch.
5. [The seams](05-the-seams.md) — Memoire as a sibling under contract:
   Hindsight, Liaison, Conclave, the redaction core, project identity, and the
   harness capture adapters.
6. [The CLI & MCP surface](06-the-cli-and-mcp-surface.md) — the HTTP surface
   with its current defaults, the command-line tools, the MCP server's four
   read tools, and the capture hooks, verified against the code.
