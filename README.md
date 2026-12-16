# RelayGuard

[![Go CI](https://github.com/paulwanjiku-hub/relayguard/actions/workflows/go.yml/badge.svg?branch=main)](https://github.com/paulwanjiku-hub/relayguard/actions/workflows/go.yml)
![Go](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)
![License](https://img.shields.io/badge/status-active-brightgreen)

Lightweight Go messaging compliance and deliverability gateway for outbound email and SMS workflows.

### Core Capabilities
* **Domain bounce quarantine:** Tracks delivery and bounce webhooks per domain and blocks outbound sends above the configured bounce rate threshold
* **SMS suppression & failover:** Enforces E.164 validation, `STOP` opt-out suppression, and automatic primary-to-backup provider failover
* **Audit trail & JSON persistence:** Records operational events and CRM sync states with atomic snapshot save/restore across restarts
* **Race-tested HTTP handlers:** Verified with `go vet` and concurrent integration tests under `-race` in CI
