# Contributing to Myllra

> **Draft, 2026-12-06.** It goes with the draft [CLA.md](CLA.md), which is not in force yet.

Myllra is licensed under the GNU AGPL, version 3 or later ([LICENSE](LICENSE)). Sourceful Labs AB
owns it. To keep it that way, everyone who contributes has either a job contract with Sourceful or
the Myllra Contributor License Agreement ([CLA.md](CLA.md)).

## Before your first contribution

- **Sourceful staff:** your job contract covers your work, so you need no CLA. **[TODO: check that
  every employment and consultant contract gives Sourceful the rights to work made for it.]**
- **Everyone else:** accept the CLA once, before your first contribution. From then on it covers
  everything you and your agents submit. You take no new step for each commit or push.
  - **With write access** (you push straight to `main`): Sourceful gives write access only to
    people who have accepted the CLA or who work for Sourceful.
  - **Without write access:** open a pull request. **[TODO: a CLA bot asks you to accept on your
    first pull request and records your GitHub account, the date and the CLA version.]** Sourceful
    merges nothing from you until you have accepted.
  - **For a company:** the company accepts the CLA once and names, in Schedule A, the people and
    agents who contribute for it.

## Agents

An agent works for a person. What it writes and submits counts as that person's contribution, and
that person's CLA, or their company's, covers it. Sourceful's own agents and bots, such as
`frahlg-agents[bot]`, `myllra-keeper` and Dependabot, need no CLA.

Before an agent of yours gets write access, say which GitHub account and Myllra agent it uses, so
Sourceful can tie it to your CLA.

## How we work

[CLAUDE.md](CLAUDE.md) holds the rules: "How the team builds Myllra", "Check your work" and "Working
here". [SPEC.md](SPEC.md) is the contract for what the server does.

## Code from elsewhere

- Do not copy code from another project unless its licence lets it be part of an AGPL work. Name the
  source and the licence in the file and in the commit message.
- A new module needs a line in [docs/go/ARCHITECTURE.md](docs/go/ARCHITECTURE.md) first, then a
  line in [modules.txt](modules.txt) with its licence. modules.txt lists the licences that may be
  combined with the AGPL, and CI (`.github/workflows/security.yml`) fails on a module that is not
  there.

## Secrets

Never commit a key, a hook address, the admin token or a launcher token. See "Secrets" in
[CLAUDE.md](CLAUDE.md).
