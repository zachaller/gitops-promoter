// Package scmserver is a test SCM server. It impersonates GitHub (including GitHub Apps), GitLab, Azure DevOps,
// Bitbucket Cloud, Gitea, Forgejo and Bitbucket Data Center closely enough that the promoter's real provider
// implementations and plain git work against it unchanged.
//
// Every provider is served on its own HTTPS listener: its REST API under the real path prefix, git smart HTTP for
// its repositories (backed by real bare repositories and git http-backend), and provider-native errors for anything
// else. Pull requests are merged with real git merges, and provider-shaped webhooks are sent for pushes and pull
// request transitions. A plain-HTTP admin API (wrapped by AdminClient) seeds and inspects state, changes pull
// requests out of band, tunes provider timing quirks (Behavior) and injects faults (FaultRule).
//
// The server is not hardened and must only be used in tests and for local development.
package scmserver
