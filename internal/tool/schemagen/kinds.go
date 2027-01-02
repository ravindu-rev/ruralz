// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"reflect"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// version is one apiVersion of the configuration resources and its source
// package, which declares every type it uses itself.
type version struct {
	// name is the package's name, the version part of apiVersion.
	name, apiVersion string
	// hub is set for the version whose field set is the hub form's
	// (docs/architecture/02-configuration-model.md, "Hub-and-spoke
	// conversion"). The Node's serve check reads resources in that form, so
	// the served-feature table holds this version's paths alone.
	hub bool
	// storable is set once a minor release before this one serves the
	// version, so that whoever goes back to that release still reads what the
	// API server stores. The CustomResourceDefinitions store objects in the
	// newest such version, whichever one is the hub's
	// (docs/engineering/04-release-versioning-and-compatibility.md "Control
	// plane and data plane version skew").
	storable bool
	// resources are the ten kinds in the canonical resource order, and
	// configs the config type of every Policy type; each carries a
	// +ruralz:policyType marker naming its type.
	resources, configs []reflect.Type
	known              wellKnown
}

// versions lists every source package, oldest first.
func versions() []version {
	return []version{v1alpha1Version(), v1beta1Version()}
}

// v1alpha1Version is ruralz/v1alpha1, the hub's field set.
func v1alpha1Version() version {
	return version{
		name:       "v1alpha1",
		apiVersion: v1alpha1.APIVersion,
		hub:        true,
		storable:   true,
		known: wellKnown{
			duration:      reflect.TypeFor[v1alpha1.Duration](),
			byteSize:      reflect.TypeFor[v1alpha1.ByteSize](),
			intOrString:   reflect.TypeFor[v1alpha1.IntOrString](),
			rawMessage:    reflect.TypeFor[json.RawMessage](),
			jsonSchemaDoc: reflect.TypeFor[v1alpha1.JSONSchemaDocument](),
			secretValue:   reflect.TypeFor[v1alpha1.SecretValue](),
			secretRef:     reflect.TypeFor[v1alpha1.SecretRef](),
			policyType:    reflect.TypeFor[v1alpha1.PolicyType](),
		},
		resources: []reflect.Type{
			reflect.TypeFor[v1alpha1.Gateway](),
			reflect.TypeFor[v1alpha1.Upstream](),
			reflect.TypeFor[v1alpha1.Plugin](),
			reflect.TypeFor[v1alpha1.Policy](),
			reflect.TypeFor[v1alpha1.Consumer](),
			reflect.TypeFor[v1alpha1.AIProvider](),
			reflect.TypeFor[v1alpha1.AIModel](),
			reflect.TypeFor[v1alpha1.Route](),
			reflect.TypeFor[v1alpha1.Environment](),
			reflect.TypeFor[v1alpha1.Cluster](),
		},
		configs: []reflect.Type{
			reflect.TypeFor[v1alpha1.AuthJWTConfig](),
			reflect.TypeFor[v1alpha1.AuthAPIKeyConfig](),
			reflect.TypeFor[v1alpha1.AuthBasicConfig](),
			reflect.TypeFor[v1alpha1.AuthMTLSConfig](),
			reflect.TypeFor[v1alpha1.AuthJWTSignConfig](),
			reflect.TypeFor[v1alpha1.AuthzCELConfig](),
			reflect.TypeFor[v1alpha1.AuthzOPAConfig](),
			reflect.TypeFor[v1alpha1.AuthzCedarConfig](),
			reflect.TypeFor[v1alpha1.AuthzIPConfig](),
			reflect.TypeFor[v1alpha1.AuthzGeoIPConfig](),
			reflect.TypeFor[v1alpha1.RateLimitConfig](),
			reflect.TypeFor[v1alpha1.QuotaConfig](),
			reflect.TypeFor[v1alpha1.ValidationJSONSchemaConfig](),
			reflect.TypeFor[v1alpha1.ValidationGraphQLConfig](),
			reflect.TypeFor[v1alpha1.CORSConfig](),
			reflect.TypeFor[v1alpha1.CacheConfig](),
			reflect.TypeFor[v1alpha1.HeadersConfig](),
			reflect.TypeFor[v1alpha1.TransformRequestConfig](),
			reflect.TypeFor[v1alpha1.TransformResponseConfig](),
			reflect.TypeFor[v1alpha1.AuthUpstreamOAuth2Config](),
			reflect.TypeFor[v1alpha1.AuthUpstreamSigV4Config](),
			reflect.TypeFor[v1alpha1.AITokenBudgetConfig](),
			reflect.TypeFor[v1alpha1.AISemanticCacheConfig](),
			reflect.TypeFor[v1alpha1.AIGuardrailConfig](),
			reflect.TypeFor[v1alpha1.AIMCPConfig](),
			reflect.TypeFor[v1alpha1.PluginConfig](),
		},
	}
}

// v1beta1Version is ruralz/v1beta1.
func v1beta1Version() version {
	return version{
		name:       "v1beta1",
		apiVersion: v1beta1.APIVersion,
		storable:   true,
		known: wellKnown{
			duration:      reflect.TypeFor[v1beta1.Duration](),
			byteSize:      reflect.TypeFor[v1beta1.ByteSize](),
			intOrString:   reflect.TypeFor[v1beta1.IntOrString](),
			rawMessage:    reflect.TypeFor[json.RawMessage](),
			jsonSchemaDoc: reflect.TypeFor[v1beta1.JSONSchemaDocument](),
			secretValue:   reflect.TypeFor[v1beta1.SecretValue](),
			secretRef:     reflect.TypeFor[v1beta1.SecretRef](),
			policyType:    reflect.TypeFor[v1beta1.PolicyType](),
		},
		resources: []reflect.Type{
			reflect.TypeFor[v1beta1.Gateway](),
			reflect.TypeFor[v1beta1.Upstream](),
			reflect.TypeFor[v1beta1.Plugin](),
			reflect.TypeFor[v1beta1.Policy](),
			reflect.TypeFor[v1beta1.Consumer](),
			reflect.TypeFor[v1beta1.AIProvider](),
			reflect.TypeFor[v1beta1.AIModel](),
			reflect.TypeFor[v1beta1.Route](),
			reflect.TypeFor[v1beta1.Environment](),
			reflect.TypeFor[v1beta1.Cluster](),
		},
		configs: []reflect.Type{
			reflect.TypeFor[v1beta1.AuthJWTConfig](),
			reflect.TypeFor[v1beta1.AuthAPIKeyConfig](),
			reflect.TypeFor[v1beta1.AuthBasicConfig](),
			reflect.TypeFor[v1beta1.AuthMTLSConfig](),
			reflect.TypeFor[v1beta1.AuthJWTSignConfig](),
			reflect.TypeFor[v1beta1.AuthzCELConfig](),
			reflect.TypeFor[v1beta1.AuthzOPAConfig](),
			reflect.TypeFor[v1beta1.AuthzCedarConfig](),
			reflect.TypeFor[v1beta1.AuthzIPConfig](),
			reflect.TypeFor[v1beta1.AuthzGeoIPConfig](),
			reflect.TypeFor[v1beta1.RateLimitConfig](),
			reflect.TypeFor[v1beta1.QuotaConfig](),
			reflect.TypeFor[v1beta1.ValidationJSONSchemaConfig](),
			reflect.TypeFor[v1beta1.ValidationGraphQLConfig](),
			reflect.TypeFor[v1beta1.CORSConfig](),
			reflect.TypeFor[v1beta1.CacheConfig](),
			reflect.TypeFor[v1beta1.HeadersConfig](),
			reflect.TypeFor[v1beta1.TransformRequestConfig](),
			reflect.TypeFor[v1beta1.TransformResponseConfig](),
			reflect.TypeFor[v1beta1.AuthUpstreamOAuth2Config](),
			reflect.TypeFor[v1beta1.AuthUpstreamSigV4Config](),
			reflect.TypeFor[v1beta1.AITokenBudgetConfig](),
			reflect.TypeFor[v1beta1.AISemanticCacheConfig](),
			reflect.TypeFor[v1beta1.AIGuardrailConfig](),
			reflect.TypeFor[v1beta1.AIMCPConfig](),
			reflect.TypeFor[v1beta1.PluginConfig](),
		},
	}
}
