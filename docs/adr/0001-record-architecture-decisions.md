# 0001. Record architecture decisions

- Status: Accepted
- Date: 2026-12-01

## Context

Hafen makes choices that shape its API, its dependencies and how it behaves in production. Contributors and users need to know why things are the way they are, and when it is safe to change them.

## Decision

We record each significant architecture decision as a short Markdown file in `docs/adr/`, using the MADR format. Files are numbered `NNNN-short-title.md` and listed in `docs/adr/README.md`.

## Options considered

- Decisions in issue and PR threads only. Hard to find later and easy to lose.
- A single design document. Grows stale and hides when and why each choice changed.

## Consequences

Every change of direction gets a new ADR. An accepted ADR's decision is never edited. A new ADR supersedes it, and the old one's status is changed to `Superseded by NNNN`.
