---
specmd: 1
id: api.view.install
title: Scheme installer for the view aggregation API
package: github.com/argoproj-labs/gitops-promoter/api/view/install
dir: api/view/install
implements:
  - api/view/install/install.go
generated: []
tests: []
depends_on:
  - api.view.v1alpha1
---

## Purpose

Conventional k8s `install` package: registers the single served version of the
`view.promoter.argoproj.io` group into a `runtime.Scheme`, for the extension apiserver
([[internal.apiserver]]).

## API

```go
// Package install registers the view aggregation API (the single v1alpha1
// version) into a scheme.
package install

import (
	"k8s.io/apimachinery/pkg/runtime"

	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
)

// Install registers the view API group (v1alpha1) into the given scheme (B1).
func Install(scheme *runtime.Scheme)
```

## Behavior

- **B1** `Install` MUST call `viewv1alpha1.AddToScheme(scheme)` and then
  `scheme.SetVersionPriority(viewv1alpha1.SchemeGroupVersion)`, panicking (via
  `k8s.io/apimachinery/pkg/util/runtime.Must`) if either returns an error.
- **B2** There is no internal/hub version and no conversion functions to register.

## Freedom

- Use of `utilruntime.Must` versus an explicit panic.
