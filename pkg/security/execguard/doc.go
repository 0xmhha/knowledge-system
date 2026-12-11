// Package execguard runs subprocesses against untrusted repositories.
//
// Runner starts a child with an allowlisted environment, an optional
// isolated HOME, a timeout, a bounded output buffer and process-group
// cleanup.
//
// Git needs more than environment control, because a repository's own
// configuration and attributes can name commands that git runs: hooks,
// fsmonitor, diff textconv and external diff drivers, filter drivers,
// signature programs, promisor upload-pack, pagers and submodule children.
// RunGit and PrepareGit are the only supported way to run git on a
// repository. They allow a reviewed set of subcommands, add per-command
// flags, override command-valued configuration keys and neutralize the
// filter drivers the repository defines. GitIsolatedEnv covers the processes
// that run git indirectly, such as the go command.
//
// A repository can also ship a program under a tool's name. ResolveTool
// looks a tool up only in PATH entries that are absolute and outside the
// repository and refuses a binary that lives inside it; Options.RepoRoot
// applies the same rule to Run and hands the child that sanitized PATH, so
// the tool cannot re-resolve a program into the repository.
// RustToolchainEnv pins the rustc, wrappers and rustup toolchain that cargo
// would otherwise take from the repository's .cargo/config.toml and
// rust-toolchain.toml.
package execguard
