// Package scmserver is a test SCM server that impersonates GitHub (including GitHub Apps), GitLab, Azure DevOps,
// Bitbucket Cloud, Gitea, Forgejo and Bitbucket Data Center closely enough that the promoter's real provider
// implementations and plain git work against it unchanged.
//
// Each provider is served over HTTPS on its own listener: its REST API under the provider's real path prefix, git
// smart HTTP for its repositories (backed by real bare repositories and git http-backend), and a provider-native 404
// for anything else. Pull requests are merged with real git merges, provider-shaped webhooks are sent for pushes and
// pull request transitions, and a plain HTTP admin API (wrapped by AdminClient) seeds and inspects state, changes pull
// requests out of band, tunes timing quirks (Behavior) and injects faults (FaultRule).
//
// The package imports nothing else from this module, so the test/scmserver Dockerfile can build it alone. It is not
// hardened and must only be used in tests and local development.
package scmserver
