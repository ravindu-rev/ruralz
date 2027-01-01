// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command pdkgen is the protoc plugin that writes every PDK's constants
// from the ruralz.plugin.v1 proto package
// (docs/engineering/02-repository-layout-and-conventions.md "buf rules"):
// buf generate runs it as the local plugin bin/protoc-gen-ruralz-pdk with
// out sdk, and for api/proto/ruralz/plugin/v1/abi.proto it writes the Go
// PDK's go/abi/abi.go, the Rust PDK's rust/src/abi/mod.rs, the TypeScript
// PDK's typescript/src/abi/index.ts and the C# PDK's
// dotnet/src/Ruralz.Pdk/Abi/Abi.g.cs, each enum as a type with its values and
// their proto comments, so guests carry no protobuf runtime. Every other
// file yields nothing.
package main

import (
	"google.golang.org/protobuf/compiler/protogen"
)

// abiProto is the proto file the PDK constants come from.
const abiProto = "ruralz/plugin/v1/abi.proto"

// Output paths, relative to the plugin's out directory, sdk.
const (
	goOut         = "go/abi/abi.go"
	rustOut       = "rust/src/abi/mod.rs"
	typeScriptOut = "typescript/src/abi/index.ts"
	csharpOut     = "dotnet/src/Ruralz.Pdk/Abi/Abi.g.cs"
)

func main() {
	protogen.Options{}.Run(generate)
}

// generate writes the PDK constants of the abi.proto among p's files.
func generate(p *protogen.Plugin) error {
	for _, f := range p.Files {
		if !f.Generate || f.Desc.Path() != abiProto {
			continue
		}
		enums := readEnums(f)
		writeGo(p.NewGeneratedFile(goOut, ""), enums)
		writeRust(p.NewGeneratedFile(rustOut, ""), enums)
		writeTypeScript(p.NewGeneratedFile(typeScriptOut, ""), enums)
		writeCSharp(p.NewGeneratedFile(csharpOut, ""), enums)
	}
	return nil
}
