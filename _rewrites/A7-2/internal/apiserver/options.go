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
	"fmt"
	"net"
	"time"

	"github.com/spf13/pflag"
	"k8s.io/apiserver/pkg/admission"
	openapinamer "k8s.io/apiserver/pkg/endpoints/openapi"
	genericapiserver "k8s.io/apiserver/pkg/server"
	genericoptions "k8s.io/apiserver/pkg/server/options"
	utilcompatibility "k8s.io/apiserver/pkg/util/compatibility"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
)

const (
	openAPITitle   = "gitops-promoter-dashboard"
	openAPIVersion = "v1alpha1"

	// shutdownWatchTerminationGracePeriod bounds how long an open watch may delay shutdown.
	shutdownWatchTerminationGracePeriod = 5 * time.Second
)

// Options configures the dashboard extension apiserver.
type Options struct {
	RecommendedOptions *genericoptions.RecommendedOptions
	// Namespace, when set, restricts the read cache to this namespace.
	Namespace string
	// ClusterScmProviderMode controls whether ClusterScmProviders are read. Empty means enabled.
	ClusterScmProviderMode promoterv1alpha1.FeatureMode
}

// NewOptions returns the default options for the dashboard extension apiserver.
func NewOptions() *Options {
	recommended := genericoptions.NewRecommendedOptions("", Codecs.LegacyCodec(viewv1alpha1.SchemeGroupVersion))
	// The resource is virtual: there is no etcd backing it.
	recommended.Etcd = nil
	// Read-only resource: no admission chain.
	recommended.Admission = nil
	// CoreAPI's --kubeconfig flag would collide with the root command's persistent --kubeconfig.
	recommended.CoreAPI = nil
	recommended.Features.EnablePriorityAndFairness = false
	// ApplyTo calls ExtraAdmissionInitializers even when Admission is nil.
	recommended.ExtraAdmissionInitializers = func(*genericapiserver.RecommendedConfig) ([]admission.PluginInitializer, error) {
		return nil, nil
	}
	return &Options{RecommendedOptions: recommended}
}

// AddFlags registers the apiserver flags on fs.
func (o *Options) AddFlags(fs *pflag.FlagSet) {
	o.RecommendedOptions.AddFlags(fs)
}

// Validate checks the options.
func (o *Options) Validate() error {
	if errs := o.RecommendedOptions.Validate(); len(errs) > 0 {
		return fmt.Errorf("invalid apiserver options: %v", errs)
	}
	return nil
}

// Config builds the apiserver configuration backed by provider.
func (o *Options) Config(provider *BundleProvider) (*Config, error) {
	if err := o.RecommendedOptions.SecureServing.MaybeDefaultWithSelfSignedCerts(
		"localhost", nil, []net.IP{net.ParseIP("127.0.0.1")}); err != nil {
		return nil, fmt.Errorf("error creating self-signed certificates: %w", err)
	}

	serverConfig := genericapiserver.NewRecommendedConfig(Codecs)
	// Without an effective version, Complete() dereferences nil.
	serverConfig.EffectiveVersion = utilcompatibility.DefaultBuildEffectiveVersion()

	// InstallAPIGroup requires both OpenAPI configs.
	serverConfig.OpenAPIConfig = genericapiserver.DefaultOpenAPIConfig(
		viewv1alpha1.GetOpenAPIDefinitions, openapinamer.NewDefinitionNamer(Scheme))
	serverConfig.OpenAPIConfig.Info.Title = openAPITitle
	serverConfig.OpenAPIConfig.Info.Version = openAPIVersion
	serverConfig.OpenAPIV3Config = genericapiserver.DefaultOpenAPIV3Config(
		viewv1alpha1.GetOpenAPIDefinitions, openapinamer.NewDefinitionNamer(Scheme))
	serverConfig.OpenAPIV3Config.Info.Title = openAPITitle
	serverConfig.OpenAPIV3Config.Info.Version = openAPIVersion

	if err := o.RecommendedOptions.ApplyTo(serverConfig); err != nil {
		return nil, fmt.Errorf("error applying recommended options: %w", err)
	}

	// Let a server with open watches shut down promptly when its context is cancelled.
	serverConfig.ShutdownWatchTerminationGracePeriod = shutdownWatchTerminationGracePeriod

	return &Config{
		GenericConfig: serverConfig,
		ExtraConfig:   ExtraConfig{Provider: provider},
	}, nil
}
