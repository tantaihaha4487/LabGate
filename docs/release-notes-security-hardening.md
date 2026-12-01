# LabGate security hardening release notes

## Summary

- Students still sign in with Google, reserve a desktop, and use their temporary password at the physical keyboard. Desktop cleanup now handles shared IPC resources and nested mounts more reliably before accepting another reservation.
- Administrators still approve terminal sign-in in the browser. Pairing codes are longer, and a new terminal sign-in no longer depends on space in a public queue.
- Machine enrollment and status reports now enforce secure transport. An existing machine's credential requires machine-specific proof or administrator access to recover.
- The server installer keeps privileged configuration and keys under root control. Repeated machine anomalies are consolidated, and browser logout requires the configured origin.

## Details

### Sign-in and browser sessions

Terminal pairing starts without creating a database record. Enter or paste the code from the terminal into the same LabGate browser approval page. The code contains three groups of eight characters and accepts entry with or without hyphens. The server authenticates the code, stores the administrator's approval, and lets the originating terminal redeem it once. A service restart expires pairings still in progress. Start a new pairing if that happens. Previously issued CLI sessions keep their ordinary expiration.

The browser logout handler checks the configured origin before expiring the session cookie. Web logout and authorized CLI logout keep their existing controls and entry points.

### Enrollment and machine transport

The shared installation secret authorizes initial registration. Recovering a credential for an existing machine requires proof of that machine's token or an authenticated administrator. The packaged installer keeps a machine-specific proof in root-only state during first enrollment so an interrupted attempt on the same machine can resume. For an older interrupted install or a machine already registered by an administrator, follow the [machine recovery steps](machines.md).

Use HTTPS for remote machine API traffic. Loopback HTTP is supported for local development. Tailscale HTTP connects directly through the kernel Tailscale interface. If the origin uses a name, the machine checks it against the local Tailscale daemon's peer list. The installer and runtime apply the same policy to readiness, enrollment, heartbeats, and queued lifecycle events. Machines that use ordinary LAN HTTP or that can reach the API only through a proxy need a direct HTTPS endpoint before upgrading their helpers.

### Server setup and audit records

The packaged server installer adopts the old default configuration and provisioning key under root ownership and grants the service group read access. Existing secrets and key material are retained. Privileged setup validates the configuration before publishing the public key atomically from a root-controlled directory. The installer checks database readiness as the service user. Database migration remains an explicit operation.

The server retains one summary per machine and anomaly category for repeated lifecycle reports. It refreshes each summary at most once every 15 minutes. Recognized reservation and session transitions retain their individual audit records, and machine acknowledgments and safety holds retain their normal behavior.

### Desktop cleanup

The machine helper reads the Linux IPC inventory incrementally, removes only objects owned or created by the guest, and rechecks the inventory. When sealing the guest home, it cleans up nested mounts within the guest home path before rechecking the mount tree. If the helper cannot verify cleanup, the desktop stays locked for recovery. Persistent-home installations continue to retain their disk-backed guest home contents.

## Upgrade order

1. Upgrade the server with the packaged installer and restart the LabGate service when ready. Confirm the existing database is available to the service user.
2. Check each machine's configured API origin. Move any plain LAN HTTP endpoint to HTTPS before upgrading the machine helpers.
3. Upgrade drained desktops using the normal machine installer. Keep the existing SSH pin, webhook token, state, and outbox. Check the first heartbeat, then verify a physical login, logout, and subsequent reservation on a representative desktop.
