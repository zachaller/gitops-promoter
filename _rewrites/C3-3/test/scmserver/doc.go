// Package scmserver is a test SCM server that impersonates the REST APIs of GitHub, GitLab, Gitea, Forgejo,
// Azure DevOps, Bitbucket Cloud and Bitbucket Data Center closely enough for the promoter's SCM providers and
// their SDKs, backed by real bare git repositories served over git smart HTTP.
//
// Each provider listens on its own HTTPS port; a plain-HTTP admin API (and the AdminClient for it) seeds
// repositories and commits, registers credentials and GitHub Apps, acts on pull requests out of band, tunes
// per-provider behavior (latency, list lag, mergeability delay, Azure DevOps completion delay, Bitbucket Cloud
// async merges, rate limits), injects faults, records every request and delivers webhooks.
package scmserver
