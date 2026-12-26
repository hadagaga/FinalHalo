## Summary

- What changed and why?

## Checklist

- [ ] Keeps the thin-harness design minimal (no unnecessary abstractions or state machines)
- [ ] `go vet ./...` and `go test -race ./...` pass
- [ ] No secrets, API keys, `config.toml`, `build/`, or internal docs included
- [ ] Updated `README.md` / `README_zh.md` or tests if behavior changed
