// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"fmt"
	"os"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// applyTelemetry starts the OTLP export of telemetry.otlp: traces,
// metrics and logs over TLS (TB-12), verified against caFile or the
// system roots. Without an endpoint the replica serves /metrics on 9902
// and writes JSON logs on stdout only. The setting applies at restart.
func (r *replica) applyTelemetry(ctx context.Context, cfg *config.Config) error {
	o := cfg.Telemetry.OTLP
	if o.Endpoint == "" {
		return nil
	}
	spec := &v1alpha1.Telemetry{OTLP: &v1alpha1.OTLP{Endpoint: o.Endpoint}}
	files := fileSecrets{}
	if o.CAFile != "" {
		b, err := os.ReadFile(o.CAFile)
		if err != nil {
			return refuse("telemetry.otlp.caFile: %w", err)
		}
		ref := v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: o.CAFile}
		files[secret.RefOf(ref)] = secret.NewValue(b)
		spec.OTLP.TLS = &v1alpha1.OTLPTLS{CACertificate: &v1alpha1.SecretValue{SecretRef: ref}}
	}
	s, err := telemetry.CompileSettings(spec, files)
	if err != nil {
		return refuse("telemetry.otlp: %w", err)
	}
	if err := r.rt.Apply(ctx, s); err != nil {
		s.Close()
		return fmt.Errorf("telemetry: %w", err)
	}
	return nil
}

// fileSecrets serves files read once at start: process configuration
// names its secrets as file paths, which apply at restart.
type fileSecrets map[secret.Ref]secret.Value

// Get returns a file's content.
func (f fileSecrets) Get(r secret.Ref) (secret.Value, bool) {
	v, ok := f[r]
	return v, ok
}

// Watch never fires: the files apply at restart.
func (fileSecrets) Watch(secret.Ref, func(secret.Value) error) func() { return func() {} }
