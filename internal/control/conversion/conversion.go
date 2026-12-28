// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package conversion is the conversion webhook of the ten
// CustomResourceDefinitions of ruralz.io, and what names it in them
// (docs/architecture/04-control-plane-and-gitops.md "Conversion webhook",
// docs/adr/0016-kubernetes-helm-and-crds.md).
//
// # Webhook
//
// A definition that serves several versions stores its objects in one of
// them, and the Kubernetes API server asks the definition's webhook for an
// object in any other: it posts a ConversionReview of
// apiextensions.k8s.io/v1 to Path and takes the converted objects out of the
// answer. Webhook answers from the request alone, by the converters every
// other part of Ruralz uses (internal/config/render.ConvertObject), so any
// replica serves it, whichever leads and whatever its Control Store holds. It
// asks for no credential, as the API server has none to show, keeps nothing
// and serves nothing else.
//
// A conversion that fails keeps the API server from reading an object it
// stores, so the webhook checks no object: one that the schema refuses is
// converted as it is. A request is answered as a whole. What it cannot serve
// is a failure in the terms of the contract, which names the object, wherever
// the request says enough to answer it; else it is an error of HTTP.
//
// Everything a request can take is bounded: its body, its objects, the text
// all requests hold together, the conversions and the connections at a time,
// and each step's time. A request over a bound that a later one may keep is
// answered 503 with Retry-After, on which the API server tries again itself.
// The records of failures name objects and never hold them.
//
// # Definitions
//
// No file can name the webhook in the definitions: the Service is that of a
// deployment, and the certificates change. The leader does (Keeper), in the
// definitions that serve several versions, once the Control Store's version
// serves them all and the webhook answers for them behind its Service. A
// definition has one webhook, so of several deployments in a cluster one is
// named, and any of them converts for all: a leader leaves the webhook of
// another deployment alone while that one answers. It never leaves one that
// does not: it replaces another deployment's by its own, and takes its own out
// where the versions differ in their apiVersion alone, which the API server
// changes without a webhook.
//
// Every change of a definition ends the watches of its objects, so a leader
// writes one only when what it says is wrong, and waits before it gives up on
// a webhook that fails.
package conversion

import "time"

const (
	// Path is the one path the webhook serves.
	Path = "/convert"

	// MaxBody bounds the body of one request.
	MaxBody = 16 << 20
	// MaxObjects bounds the objects of one request.
	MaxObjects = 10_000
	// MaxText bounds the bytes of the bodies and answers all requests hold at
	// a time, beside the first FirstText bytes of each.
	MaxText = 64 << 20
	// FirstText is what a request holds without a part of MaxText.
	FirstText = 64 << 10
	// MaxConnections bounds the connections at a time; the next one waits.
	MaxConnections = 512
	// MaxWait bounds how long a request waits for its turn to convert.
	MaxWait = 10 * time.Second

	// MaxHeaderBytes bounds the header of a request.
	MaxHeaderBytes = 16 << 10
	// ReadHeaderTimeout bounds how long the header of a request takes.
	ReadHeaderTimeout = 10 * time.Second
	// ReadTimeout bounds how long a request takes, its header and its body.
	ReadTimeout = 15 * time.Second
	// WriteTimeout bounds a request with its answer: it is the time the API
	// server gives it.
	WriteTimeout = 30 * time.Second
	// IdleTimeout is longer than the 90 s after which the API server closes an
	// idle connection, so that none closes under a request.
	IdleTimeout = 120 * time.Second

	// LogInterval is how often a record tells of failed requests at most.
	LogInterval = time.Minute
	// maxMessage bounds the message of a failure in bytes.
	maxMessage = 1024
)
