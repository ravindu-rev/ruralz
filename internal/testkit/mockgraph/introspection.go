// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockgraph

import "strings"

// Introspection returns the operation that the tools of clients send to read a whole
// schema, as the reference implementation of GraphQL writes it. wrappers is how many
// lists and non-null types it follows around a type: seven in older tools, which makes
// 13 levels of fields, and nine in newer ones, which makes 15.
func Introspection(wrappers int) string {
	return `query IntrospectionQuery {
  __schema {
    description
    queryType { name kind }
    mutationType { name kind }
    subscriptionType { name kind }
    types { ...FullType }
    directives {
      name
      description
      isRepeatable
      locations
      args(includeDeprecated: true) { ...InputValue }
    }
  }
}

fragment FullType on __Type {
  kind
  name
  description
  specifiedByURL
  isOneOf
  fields(includeDeprecated: true) {
    name
    description
    args(includeDeprecated: true) { ...InputValue }
    type { ...TypeRef }
    isDeprecated
    deprecationReason
  }
  inputFields(includeDeprecated: true) { ...InputValue }
  interfaces { ...TypeRef }
  enumValues(includeDeprecated: true) {
    name
    description
    isDeprecated
    deprecationReason
  }
  possibleTypes { ...TypeRef }
}

fragment InputValue on __InputValue {
  name
  description
  type { ...TypeRef }
  defaultValue
  isDeprecated
  deprecationReason
}

fragment TypeRef on __Type {
  kind
  name` + strings.Repeat(" ofType { kind name", wrappers) + strings.Repeat(" }", wrappers) + `
}
`
}
