# Security Policy

FinalHalo is a thin agent harness with **no built-in sandbox, command approval, or privilege isolation**. Model-generated `bash` and `python3` commands execute directly with the permissions of the host process. Always run FinalHalo inside an isolated container or VM without host credentials or Docker socket access.

## Reporting a Vulnerability

Please **do not** open a public issue for security vulnerabilities (such as credential leakage, path-guard bypasses, or unsafe command/process handling).

Instead, report vulnerabilities privately through **GitHub Security Advisories** (`Security` tab -> `Report a vulnerability`) with:

- Affected version or commit SHA
- Minimal reproduction steps (with all API keys and `FINALHALO_DB_KEY` removed)
- Expected vs. actual behavior and potential impact

## Supported Versions

During the `0.0.x` beta stage, security fixes are applied to the latest `main` branch and tagged releases.
