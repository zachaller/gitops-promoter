# Writing a spec from existing code

Read `specs/SPEC_LANGUAGE.md` first and use `specs/internal.labels.spec.md` as the model.
`specs/UNITS.md` says which files each unit owns and gives the unit ids to use in `[[links]]`.

The test of a spec is a **blind rewrite**: someone deletes the unit's source files *and its tests*,
reads only the spec (plus the rest of the repository), re-implements the unit, and then the original
tests are put back and must pass. So:

1. **Read the tests first.** Every assertion in the unit's held-out tests must be derivable from the
   spec. Walk each `It(...)`/`Test...` and make sure a rule covers it. Exact strings that tests compare
   (errors, condition reasons/messages, annotation and label keys, event reasons, metric names and labels,
   HTTP status codes and bodies, log lines only if asserted) go in verbatim.
2. **Then read the implementation** and capture behavior the tests do not cover but users or other
   units rely on: reconcile ordering, requeue intervals, status fields written and when, finalizers,
   owner references, which objects are watched and how events map to reconcile requests, RBAC markers,
   metrics, git commands and their arguments/trailers, SCM API calls and the fields sent.
3. **API section**: copy every declaration that other packages or the tests use, exactly (types with all
   fields and struct tags, function/method signatures, constants and their values, kubebuilder/RBAC
   markers verbatim). Unexported identifiers used by the unit's tests or by sibling files of the same
   package MUST be listed too. Run `go run ./hack/speccheck specs/<id>.spec.md` until it reports
   0 problems.
4. **Describe behavior, not code.** Rules say what must be observable, not how the original wrote it.
   Do not paste function bodies. Algorithms are spelled out only when the output depends on them
   (sort orders, tie-breaks, hashing/naming schemes, truncation, retry/backoff schedules).
5. **Be explicit about time and order.** Tests for controllers observe intermediate states through
   `Eventually`. State which status fields are set in which reconcile step, requeue durations, and what
   happens on conflicts and missing objects.
6. **Freedom** must list the things a rewriter should not bother matching.
7. Size: as long as needed and no longer. Large controllers typically need 150–400 lines of spec.
   Prefer tables for literal sets and examples.
8. Generated-only units: front matter lists the files under `generated`, `implements: []`, and the
   body says how to regenerate them (the Makefile target and generator) in `## Purpose`, plus a one-line
   `## API` code block naming the package, a `## Behavior` rule saying the files MUST be regenerated, not
   hand-written, and `## Freedom`.

Do not modify any source or test file. Only create files under `specs/`.
