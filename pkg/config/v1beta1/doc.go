// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package v1beta1 holds the Go types of the ruralz/v1beta1 configuration
// resources: the envelope, the ten kinds and the config of every Policy type.
// The version succeeds ruralz/v1alpha1, which is deprecated.
//
// These types are the single source of the published JSON Schema of their
// apiVersion. Run `go generate ./pkg/config/v1beta1` to regenerate the
// authoring and rendered views under api/schema/ruralz/v1beta1; the generated
// schema, not these types, is the contract every loading path validates
// against (docs/engineering/02-repository-layout-and-conventions.md, Schema
// generation from Go types).
//
// The package holds the kinds, fields, defaults and checks of
// pkg/config/v1alpha1, so a resource converts between the two versions
// without loss and one content has one digest whichever version it is
// written in (docs/architecture/02-configuration-model.md, Hub-and-spoke
// conversion). It declares every type itself, so either package can go away
// with its version. A change to one package is made in the other too, all but
// the schema level: what shipped with the first release of ruralz/v1beta1 is
// level 0 here and carries no +ruralz:since, whatever level it has in
// ruralz/v1alpha1, and what a later release adds counts from there. The tests
// of internal/tool/schemagen compare the two packages.
//
// Doc comments become schema descriptions. Lines that start with "+ruralz:"
// are markers: they are stripped from the description and emit schema
// keywords. Optional booleans and numbers, and optional fields whose default
// is not the Go zero value, are pointers so that an explicit false or 0
// survives decoding. A +ruralz:default value must satisfy the field's own
// keywords, and every +ruralz:secret field also carries +ruralz:impact with
// security; schemagen rejects the types otherwise.
//
// Four string fields are pointers under that presence rule.
// AuthAPIKeyConfig.Header and ActiveHealthCheck.Path carry schema defaults
// (x-api-key and /) that the loader materializes only inside a present
// parent, so code reading them dereferences the pointer and applies the
// same default when the parent object is absent. HeaderRequestSet.Value and
// HeaderResponseSet.Value have no default: the pointer tells an explicit
// empty value from an absent one.
package v1beta1

//go:generate go run ../../../internal/tool/schemagen -out ../../../api/schema/ruralz/v1beta1
