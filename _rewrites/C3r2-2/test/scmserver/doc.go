// Package scmserver is a test-only fake SCM server. It impersonates GitHub (including GitHub Apps), GitLab,
// Azure DevOps, Bitbucket Cloud, Gitea, Forgejo and Bitbucket Data Center closely enough that the promoter's real
// provider implementations and plain git work against it unchanged.
//
// Each provider gets its own HTTPS listener serving the provider's REST API under its real path prefix and git
// smart HTTP for the provider's repositories. Repositories are real bare git repositories on disk; pull requests
// are merged with real git merges; push and pull request events are delivered as provider-shaped webhooks.
//
// A plain-HTTP admin API (and the Go AdminClient) seeds state, inspects it, changes pull requests out of band,
// tunes provider timing quirks (Behavior) and injects faults (FaultRule).
//
// The server is not hardened: use it only in tests and local development.
package scmserver
