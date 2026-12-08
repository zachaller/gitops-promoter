#!/usr/bin/env bash
# Counting wrapper for git, installed as "git" first on PATH by hack/bench-shared-clone.sh.
# It appends the git subcommand of each invocation to @CALLS@ and then execs the real git.
# The placeholders are filled in by the runner script; the controller's child env is replaced, so
# nothing here may depend on environment variables.
sub=""
skip=0
for a in "$@"; do
  if [ "$skip" = 1 ]; then skip=0; continue; fi
  case "$a" in
    -C|-c|--git-dir|--work-tree|--namespace|--exec-path) skip=1 ;;
    -*) ;;
    *) sub="$a"; break ;;
  esac
done
echo "${sub:-none}" >> "@CALLS@"
exec "@REAL_GIT@" "$@"
