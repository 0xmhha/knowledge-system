// Package rpcplugin implements the CKS-EXT-1 out-of-process stdio JSON-RPC 2.0
// protocol for executing knowledge extractor plugins in isolated child process
// groups without direct database credentials or storage write handles.
//
// Trust & Isolation Model:
//   - Plugins are operator-installed trusted code, NOT an OS-level kernel
//     sandbox (there is no seccomp, AppArmor, namespace, or chroot isolation).
//   - Defense-in-depth is enforced at the host boundary via: (1) a sanitized
//     environment allowlist, (2) an explicit isolated working directory rather
//     than the caller's cwd, (3) process-group termination with bounded
//     cmd.WaitDelay cleanup and a 64 KiB stderr cap, (4) strict JSON-RPC
//     method allowlisting and 8 MiB frame limits, (5) host-bound plugin
//     principals (ext:<manifestName>@<binarySHA256[:12]>) enforced across every
//     proposal and audit log entry, and (6) Gate 2 anti-poisoning quarantine
//     forcing ActiveInRetrieval=false.
package rpcplugin
