# Ruralz.Pdk

The Plugin development kit of Ruralz for C#: write a WASM Plugin of Ruralz Gateway as a static class with one method per Phase.

**This package is experimental.** It builds a Plugin with Microsoft's NativeAOT-LLVM, an experimental compiler that Microsoft does not support, may change and may end. The PDKs for Rust, Go and TypeScript build on released toolchains.

## What a build needs

- Windows x64, Linux x64 or Linux arm64. The compiler does not run on macOS.
- The .NET SDK 10.0.401, and `WASI_SDK_PATH` with the directory of [WASI SDK 29](https://github.com/WebAssembly/wasi-sdk/releases/tag/wasi-sdk-29).
- The `ruralz` CLI, which makes the project, builds the module and runs its tests.

## Start

```bash
ruralz plugin init --language csharp geo-block
cd geo-block
ruralz plugin build
ruralz plugin test
```

`ruralz plugin init` writes the project with everything pinned: the version of the .NET SDK, the two package sources and the digest of every package. The compiler is not on nuget.org: the project takes it, and nothing else, from the feed of the .NET team's experiments.

## A Plugin

```csharp
using System.Text.Json;
using Ruralz.Pdk;

[Plugin]
static class GeoBlock
{
    static string blocked = "";

    internal static void Configure(JsonElement config) =>
        blocked = config.GetProperty("blocked").GetString()!;

    internal static PhaseResult OnRequestHeaders()
    {
        if (Host.GetRequestHeader("x-country") != blocked)
        {
            return PhaseResult.Continue;
        }
        Host.SendResponse(403, "blocked");
        return PhaseResult.Respond;
    }
}
```

- The package writes the exports of Plugin ABI v1 from the class: one for each method that is named as a Phase, from `OnRequestHeaders` to `OnLog`, and `OnChunk`. The Phases of `plugin.yaml` are the same ones.
- `Host` holds the Host Functions. Each returns its value, `null` where a value may be absent, or throws a `HostException` with the error of the ABI. A `HostException` that a Phase method does not catch makes the Policy's `failureMode` decide; any other exception discards the instance.
- `Configure` takes the config as a `JsonElement`, or its JSON text as a `ReadOnlySpan<byte>`. It refuses the config when it throws or returns `false`. A key of the config arrives as a handle: `new Key(handle)` signs, verifies and computes HMACs with it.
- Static fields last as long as the instance, which serves many requests one after another and one at a time.

The section [C# PDK](https://github.com/ravindu-rev/ruralz/blob/main/docs/architecture/05-wasm-plugin-system.md#c-pdk) of the documentation says what a Plugin may rely on, how much memory it takes and what the compiler does not do.

## License

Apache-2.0. `THIRD_PARTY_LICENSES` lists the software that a Plugin built with the package holds, the runtime of .NET among it: a Plugin that you publish carries these licenses too.
