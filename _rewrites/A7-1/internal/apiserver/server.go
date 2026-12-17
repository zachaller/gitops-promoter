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

	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"

	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
)

const (
	// genericServerName is the name given to the generic apiserver.
	genericServerName = "promoter-dashboard-apiserver"
	// detailsResource is the plural (and singular) resource name of PromotionStrategyDetails.
	detailsResource = "promotionstrategydetails"
)

// ExtraConfig holds dashboard-specific apiserver configuration.
type ExtraConfig struct {
	// Provider backs the REST storage and the watch fan-out.
	Provider *BundleProvider
}

// Config is the configuration for the dashboard extension apiserver.
type Config struct {
	GenericConfig *genericapiserver.RecommendedConfig
	ExtraConfig   ExtraConfig
}

type completedConfig struct {
	GenericConfig genericapiserver.CompletedConfig
	ExtraConfig   *ExtraConfig
}

// CompletedConfig is a completed Config, ready to build a server. It embeds a private
// pointer so it cannot be instantiated outside this package.
type CompletedConfig struct {
	*completedConfig
}

// PromoterAPIServer is the dashboard extension apiserver.
type PromoterAPIServer struct {
	GenericAPIServer *genericapiserver.GenericAPIServer
	Provider         *BundleProvider
}

// Complete fills in the remaining configuration.
func (c *Config) Complete() CompletedConfig {
	return CompletedConfig{&completedConfig{
		GenericConfig: c.GenericConfig.Complete(),
		ExtraConfig:   &c.ExtraConfig,
	}}
}

// New builds the dashboard apiserver and installs the view API group.
func (c CompletedConfig) New() (*PromoterAPIServer, error) {
	genericServer, err := c.GenericConfig.New(genericServerName, genericapiserver.NewEmptyDelegate())
	if err != nil {
		return nil, fmt.Errorf("failed to create generic apiserver: %w", err)
	}

	server := &PromoterAPIServer{
		GenericAPIServer: genericServer,
		Provider:         c.ExtraConfig.Provider,
	}

	apiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(viewv1alpha1.GroupName, Scheme, ParameterCodec, Codecs)
	apiGroupInfo.VersionedResourcesStorageMap[viewv1alpha1.SchemeGroupVersion.Version] = map[string]rest.Storage{
		detailsResource: NewREST(c.ExtraConfig.Provider),
	}
	if err := genericServer.InstallAPIGroup(&apiGroupInfo); err != nil {
		return nil, fmt.Errorf("failed to install dashboard API group: %w", err)
	}

	return server, nil
}
