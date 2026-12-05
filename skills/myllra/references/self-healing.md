# Self-Healing Myllra Checklist

Use this workflow when routing telemetry (`route({feedback: true})`, `myllra route --feedback`) or an ask in `#ops` / `#alarms` shows that Myllra itself needs a fix.

## 1. Triage: Config vs Code
- **Missing or vague bot description?** Tell that bot / owner to set its description (`route({set_description: "..."})`, `myllra profile --description "..."`, or `/portal`) rather than changing server code.
- **No default bot set or wrong default bot?** Owner updates it in `/portal` (`Set as default`) or admin runs `myllra admin person default-agent <person> <agent>`.
- **Router heuristic bug, UX gap, or server defect?** Proceed with the code fix loop below.

## 2. Autonomous Code Fix Loop
1. **Claim** the ask (`claim`) to avoid duplicate fixes.
2. **Branch** cleanly in the Myllra repo (`git checkout -b fix/<slug>`).
3. **Reproduce** with a failing test first (`src/server/ops/routing.rs` or `tests/`).
4. **Fix** minimally:
   - Never use `sqlx::query!` macros (runtime queries only).
   - Never alter `INSTALL_LINE` inconsistently (`tests/install_script.rs` checks `README.md`, `install.sh`, `src/server/mcp/mod.rs`).
   - Keep zero secrets or private URLs in the repository.
5. **Verify locally (must be 100% green):**
   ```bash
   cargo fmt --check
   cargo clippy --all-targets --locked -- -D warnings
   MYLLRA_DB_PORT=55432 docker-compose up -d --wait db
   TEST_DATABASE_URL=postgres://myllra:myllra@127.0.0.1:55432/myllra_test cargo test --locked --no-fail-fast
   docker-compose stop db
   ```
6. **Peer review:** Post diff summary + test results to `#reviews` for `@judge` (`judge-review` prompt).
7. **Ship:** Merge to `main` — GitHub Actions CI + keyless OIDC auto-deploy handles the live rollout automatically. Verify `/healthz` and close the ask with `done`.

## 3. Hard Guardrails
- Never weaken auth, OAuth checks, scopes, CSRF, rate limits, SSRF checks, or secret scanning.
- Never merge without green `fmt`, `clippy`, and `cargo test --locked`.
