// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// PostmanSchema is the schema URL of a Postman Collection v2.1.0.
const PostmanSchema = "https://schema.getpostman.com/json/collection/v2.1.0/collection.json"

// baseURLVariable is the collection variable every request URL starts
// with.
const baseURLVariable = "baseUrl"

// collection is a Postman Collection v2.1.0, its members in the order
// they are written.
type collection struct {
	Info     collectionInfo `json:"info"`
	Item     []item         `json:"item"`
	Variable []variable     `json:"variable"`
}

// collectionInfo is the info member of a collection.
type collectionInfo struct {
	Name   string `json:"name"`
	Schema string `json:"schema"`
}

// item is one request of a collection.
type item struct {
	Name    string      `json:"name"`
	Request itemRequest `json:"request"`
}

// itemRequest is an item's request.
type itemRequest struct {
	Method string `json:"method"`
	Header []pair `json:"header,omitempty"`
	// Body is a rawBody, a fileBody or nil.
	Body        any        `json:"body,omitempty"`
	URL         requestURL `json:"url"`
	Description string     `json:"description,omitempty"`
}

// pair is one request header or query parameter. Postman does not send a
// disabled one.
type pair struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Disabled bool   `json:"disabled,omitempty"`
}

// rawBody is a raw request body.
type rawBody struct {
	Mode    string      `json:"mode"`
	Raw     string      `json:"raw"`
	Options bodyOptions `json:"options"`
}

// bodyOptions are the options of a raw body.
type bodyOptions struct {
	Raw rawOptions `json:"raw"`
}

// rawOptions name the language of a raw body.
type rawOptions struct {
	Language string `json:"language"`
}

// fileBody is a request body that is the content of a file.
type fileBody struct {
	Mode string     `json:"mode"`
	File fileSource `json:"file"`
}

// fileSource says which file: null for one that the user of the collection
// picks.
type fileSource struct {
	Src *string `json:"src"`
}

// requestURL is a request's URL: its raw form, host and path segments,
// its query parameters and the path variables it names.
type requestURL struct {
	Raw      string     `json:"raw"`
	Host     []string   `json:"host"`
	Path     []string   `json:"path"`
	Query    []pair     `json:"query,omitempty"`
	Variable []variable `json:"variable,omitempty"`
}

// variable is a collection or path variable.
type variable struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Postman returns the Postman Collection v2.1.0 of ops, the operations
// Operations returned for v, as JSON indented by two spaces, without HTML
// escaping and with a final newline (package documentation, "Postman").
func Postman(v *hub.Validated, ops []Operation) ([]byte, error) {
	c := collection{Item: []item{}, Variable: []variable{{Key: baseURLVariable, Value: baseURL(v)}}}
	if v != nil && v.Bundle != nil {
		c.Info = collectionInfo{Name: gatewayName(v.Bundle), Schema: PostmanSchema}
	} else {
		c.Info = collectionInfo{Schema: PostmanSchema}
	}
	for _, op := range documentOrder(ops) {
		c.Item = append(c.Item, item{Name: op.OperationID, Request: postmanRequest(op)})
		name, verb, ok := cutCapture(op.Path[strings.LastIndexByte(op.Path, '/')+1:])
		if ok && verb != "" && !slices.ContainsFunc(c.Variable, func(v variable) bool { return v.Key == variableOf(name) }) {
			c.Variable = append(c.Variable, variable{Key: variableOf(name)})
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c); err != nil {
		return nil, fmt.Errorf("export: encode the Postman collection: %w", err)
	}
	return buf.Bytes(), nil
}

// variableOf returns the name of the collection variable for a capture that a
// path variable of Postman cannot be, since that is a whole segment: one with a
// custom verb behind it.
func variableOf(capture string) string {
	if capture == baseURLVariable {
		return capture + "-2"
	}
	return capture
}

// postmanRequest returns the request of op: its method, its URL and what is to be
// said of it, its query parameters and header fields, each with an empty value and
// disabled unless the operation needs it, and with a body schema a JSON
// content-type and an empty raw JSON body, or a file for a body of any content.
func postmanRequest(op Operation) itemRequest {
	segs := strings.Split(strings.TrimPrefix(op.Path, "/"), "/")
	var variables []variable
	for i, s := range segs {
		switch name, verb, ok := cutCapture(s); {
		case ok && verb == "":
			segs[i] = ":" + name
			variables = append(variables, variable{Key: name})
		case ok:
			segs[i] = "{{" + variableOf(name) + "}}" + verb
		}
	}
	host := "{{" + baseURLVariable + "}}"
	r := itemRequest{Method: op.Method, Description: op.Description, URL: requestURL{
		Raw: host + "/" + strings.Join(segs, "/"), Host: []string{host}, Path: segs, Variable: variables,
	}}
	switch {
	case op.Body != nil:
		r.Header = []pair{{Key: "content-type", Value: "application/json"}}
		r.Body = rawBody{Mode: "raw", Options: bodyOptions{Raw: rawOptions{Language: "json"}}}
	case op.AnyBody:
		r.Body = fileBody{Mode: "file"}
	}
	before := "?"
	for _, p := range op.Params {
		switch p.In {
		case InPath:
			// It is in the path above.
		case InHeader:
			r.Header = append(r.Header, pair{Key: p.Name, Disabled: !p.Required})
		case InQuery:
			// Postman sends what the collection holds, so a name is escaped there.
			name := strings.ReplaceAll(url.QueryEscape(p.Name), "+", "%20")
			r.URL.Query = append(r.URL.Query, pair{Key: name, Disabled: !p.Required})
			if p.Required {
				// The raw URL has what is sent alone.
				r.URL.Raw += before + name + "="
				before = "&"
			}
		}
	}
	return r
}

// baseURL returns <protocol>://localhost:<port> of the Gateway's first
// http or https listener by name, or "" without one. A listener for devices
// takes no request.
func baseURL(v *hub.Validated) string {
	if v == nil || v.Bundle == nil {
		return ""
	}
	g := v.Bundle.Gateway()
	if g == nil {
		return ""
	}
	on := slices.DeleteFunc(slices.Clone(g.Spec.Listeners), func(l v1alpha1.Listener) bool { return hub.TakesDevices(l.Protocol) })
	if len(on) == 0 {
		return ""
	}
	l := slices.MinFunc(on, func(a, b v1alpha1.Listener) int { return cmp.Compare(a.Name, b.Name) })
	return string(l.Protocol) + "://localhost:" + strconv.Itoa(int(l.Port))
}
