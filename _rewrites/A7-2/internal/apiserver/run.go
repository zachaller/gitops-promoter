/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package apiserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	clientrest "k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/controller"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// servingCertPollInterval is how often Run checks for a mounted serving certificate.
const servingCertPollInterval = 2 * time.Second

// dashboardRuntime holds the components started by run.
type dashboardRuntime struct {
	readCache cache.Cache
	provider  *BundleProvider
	server    *PromoterAPIServer
}

// newDashboardRuntime wires the read cache, the bundle provider and the apiserver. It starts nothing
// and waits for nothing, so it works with an already-cancelled ctx. authz, when non-nil, replaces the
// delegated authorizer.
func newDashboardRuntime(ctx context.Context, restConfig *clientrest.Config, opts *Options, authz authorizer.Authorizer) (*dashboardRuntime, error) {
	cacheOpts := cache.Options{
		Scheme:           utils.GetScheme(),
		DefaultTransform: cacheTransform(),
	}
	if opts.Namespace != "" {
		cacheOpts.DefaultNamespaces = map[string]cache.Config{opts.Namespace: {}}
	}
	readCache, err := cache.New(restConfig, cacheOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to create read cache: %w", err)
	}

	if err := controller.RegisterGatePromotionStrategyRefFieldIndexes(ctx, readCache); err != nil {
		return nil, fmt.Errorf("failed to register gate field indexes: %w", err)
	}

	clusterScmProviderEnabled := opts.ClusterScmProviderMode != promoterv1alpha1.FeatureModeDisabled
	provider := NewBundleProvider(readCache, opts.Namespace, clusterScmProviderEnabled)
	if err := provider.SetupInformers(ctx); err != nil {
		return nil, fmt.Errorf("failed to set up informers: %w", err)
	}

	config, err := opts.Config(provider)
	if err != nil {
		return nil, fmt.Errorf("failed to build apiserver config: %w", err)
	}
	if authz != nil {
		config.GenericConfig.Authorization.Authorizer = authz
	}

	server, err := config.Complete().New()
	if err != nil {
		return nil, fmt.Errorf("failed to create apiserver: %w", err)
	}

	return &dashboardRuntime{
		readCache: readCache,
		provider:  provider,
		server:    server,
	}, nil
}

// run starts the read cache, waits for it to sync, then runs the bundle provider and the apiserver
// until ctx is done.
func (d *dashboardRuntime) run(ctx context.Context) error {
	group, groupCtx := errgroup.WithContext(ctx)

	group.Go(func() error {
		if err := d.readCache.Start(groupCtx); err != nil {
			return fmt.Errorf("read cache stopped: %w", err)
		}
		return nil
	})

	if !d.readCache.WaitForCacheSync(groupCtx) {
		_ = group.Wait()
		return errors.New("failed to sync read cache")
	}

	group.Go(func() error {
		d.provider.Run(groupCtx)
		return nil
	})
	group.Go(func() error {
		if err := d.server.GenericAPIServer.PrepareRun().RunWithContext(groupCtx); err != nil {
			return fmt.Errorf("apiserver stopped: %w", err)
		}
		return nil
	})

	if err := group.Wait(); err != nil {
		return fmt.Errorf("apiserver run group exited: %w", err)
	}
	return nil
}

// Run validates options, waits for a mounted serving certificate when one is configured, and runs
// the dashboard apiserver until ctx is done.
func Run(ctx context.Context, restConfig *clientrest.Config, opts *Options) error {
	if err := opts.Validate(); err != nil {
		return err
	}

	if secureServing := opts.RecommendedOptions.SecureServing; secureServing != nil {
		certKey := secureServing.ServerCert.CertKey
		if certKey.CertFile != "" && certKey.KeyFile != "" {
			if err := waitForServingCert(ctx, certKey.CertFile, certKey.KeyFile, servingCertPollInterval); err != nil {
				if errors.Is(err, context.Canceled) {
					return nil
				}
				return err
			}
		}
	}

	rt, err := newDashboardRuntime(ctx, restConfig, opts, nil)
	if err != nil {
		return err
	}
	return rt.run(ctx)
}

// waitForServingCert blocks until both files exist and are non-empty, or ctx is done. The certificate
// is typically mounted from a Secret that cert rotation fills in after the pod starts.
func waitForServingCert(ctx context.Context, certFile, keyFile string, interval time.Duration) error {
	present := func(context.Context) (bool, error) {
		return nonEmptyFile(certFile) && nonEmptyFile(keyFile), nil
	}
	if ok, _ := present(ctx); ok {
		return nil
	}

	log.Info("waiting for serving certificate", "certFile", certFile, "keyFile", keyFile)
	if err := wait.PollUntilContextCancel(ctx, interval, false, present); err != nil {
		return fmt.Errorf("waiting for serving certificate: %w", err)
	}
	log.Info("serving certificate is present", "certFile", certFile, "keyFile", keyFile)
	return nil
}

// nonEmptyFile reports whether path exists and has a size greater than zero.
func nonEmptyFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}
