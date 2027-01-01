// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Collections.Generic;
using System.Collections.Immutable;
using System.Diagnostics.CodeAnalysis;
using System.IO;
using System.Linq;
using Microsoft.CodeAnalysis;
using Microsoft.CodeAnalysis.CSharp;
using Microsoft.CodeAnalysis.Diagnostics;
using Ruralz.Pdk.Generators;

namespace Ruralz.Pdk.Tests;

/// <summary>The source that the generator adds to a Plugin, and what it refuses.</summary>
internal static class GeneratorTests
{
    private const string Usings = "using System; using System.Text.Json; using Ruralz.Pdk;\n";

    /// <summary>A build that sets one property, the platform of the project.</summary>
    private sealed class Options(string platform) : AnalyzerConfigOptionsProvider
    {
        private sealed class Global(string platform) : AnalyzerConfigOptions
        {
            public override bool TryGetValue(string key, [NotNullWhen(true)] out string? value)
            {
                value = key == "build_property.RuntimeIdentifier" ? platform : null;
                return value is not null;
            }
        }

        public override AnalyzerConfigOptions GlobalOptions { get; } = new Global(platform);

        public override AnalyzerConfigOptions GetOptions(SyntaxTree tree) => GlobalOptions;

        public override AnalyzerConfigOptions GetOptions(AdditionalText textFile) => GlobalOptions;
    }

    private static CSharpCompilation Compile(string source) => CSharpCompilation.Create(
        "plugin",
        [CSharpSyntaxTree.ParseText(Usings + source, path: "Plugin.cs")],
        [.. ((string)AppContext.GetData("TRUSTED_PLATFORM_ASSEMBLIES")!).Split(Path.PathSeparator)
            .Append(typeof(PluginAttribute).Assembly.Location)
            .Distinct()
            .Where(static path => path.Length > 0)
            .Select(static path => MetadataReference.CreateFromFile(path))],
        new CSharpCompilationOptions(OutputKind.DynamicallyLinkedLibrary, nullableContextOptions: NullableContextOptions.Enable));

    private static CSharpGeneratorDriver Driver(string platform = "wasi-wasm") => CSharpGeneratorDriver.Create(
        [new ExportsGenerator().AsSourceGenerator()],
        optionsProvider: new Options(platform),
        driverOptions: new GeneratorDriverOptions(default, trackIncrementalGeneratorSteps: true));

    /// <summary>
    /// Returns the source that a Plugin gets, <see langword="null"/> for none, and
    /// every problem as the number of its line, its ID and what it is about.
    /// </summary>
    private static (string? Source, string[] Problems) Run(string source, string platform = "wasi-wasm")
    {
        GeneratorDriver driver = Driver(platform).RunGeneratorsAndUpdateCompilation(Compile(source), out Compilation output, out ImmutableArray<Diagnostic> problems);
        GeneratorRunResult result = driver.GetRunResult().Results.Single();
        Expect.Equal(result.Exception, null, "what the generator threw");
        if (problems.IsEmpty)
        {
            Diagnostic[] errors = [.. output.GetDiagnostics().Where(static d => d.Severity >= DiagnosticSeverity.Warning)];
            Expect.Equal<string>([.. errors.Select(static d => d.ToString())], [], "what the compiler says of the Plugin");
        }
        return (
            result.GeneratedSources.IsEmpty ? null : result.GeneratedSources.Single().SourceText.ToString(),
            [.. problems.Select(static d => $"{(d.Location == Location.None ? 0 : d.Location.GetLineSpan().StartLinePosition.Line)} {d.Id} {d.GetMessage(System.Globalization.CultureInfo.InvariantCulture)}")]);
    }

    /// <summary>The exports of a generated source, and the line that runs each.</summary>
    private static string[] Exports(string source) =>
        [.. source.Split('\n').Where(static l => l.Contains("EntryPoint", StringComparison.Ordinal)).Select(static l => l.Split('"')[1])];

    [Test]
    private static void APluginExportsThePhasesItImplements()
    {
        (string Method, string Name, string Export)[] phases =
        [
            ("OnRequestHeaders", "onRequestHeaders", "rz_on_request_headers"),
            ("OnRequestBody", "onRequestBody", "rz_on_request_body"),
            ("OnRoute", "onRoute", "rz_on_route"),
            ("OnUpstreamRequest", "onUpstreamRequest", "rz_on_upstream_request"),
            ("OnUpstreamResponseHeaders", "onUpstreamResponseHeaders", "rz_on_upstream_response_headers"),
            ("OnUpstreamResponseBody", "onUpstreamResponseBody", "rz_on_upstream_response_body"),
            ("OnResponse", "onResponse", "rz_on_response"),
            ("OnLog", "onLog", "rz_on_log"),
            ("OnChunk", "onChunk", "rz_on_chunk"),
        ];
        foreach ((string method, string name, string export) in phases)
        {
            (string? source, string[] problems) = Run($"[Plugin] static class P {{ internal static PhaseResult {method}() => PhaseResult.Continue; }}");
            Expect.Equal<string>(problems, [], method);
            Expect.Equal<string>(Exports(source!), ["rz_configure", export], $"the exports for {method}");
            Expect.True(source!.Contains($"Run(\"{name}\", static () => global::P.{method}())", StringComparison.Ordinal), source);
        }
        // All of them, in the order of the lifecycle whatever the order of the class.
        string all = string.Concat(phases.Reverse().Select(static p => $"public static PhaseResult {p.Method}() => PhaseResult.Continue;\n"));
        Expect.Equal<string>(
            Exports(Run($"[Plugin] public static class P {{ {all} }}").Source!),
            ["rz_configure", .. phases.Select(static p => p.Export)],
            "the exports of a Plugin of every Phase");
    }

    [Test]
    private static void ConfigureTakesTheConfigAsItAsks()
    {
        foreach ((string method, string call) in ((string, string)[])[
            ("", "\n            return true;"),
            ("static void Configure(JsonElement config) { }", "global::N.P.Configure(global::Ruralz.Pdk.PluginRuntime.Parse(config));\n            return true;"),
            ("public static bool Configure(JsonElement config) => true;", "return global::N.P.Configure(global::Ruralz.Pdk.PluginRuntime.Parse(config));"),
            ("internal static void Configure(ReadOnlySpan<byte> config) { }", "global::N.P.Configure(config);\n            return true;"),
            ("internal static bool Configure(ReadOnlySpan<byte> config) => true;", "return global::N.P.Configure(config);")])
        {
            string source = method.Replace("static void Configure(JsonElement", "internal static void Configure(JsonElement", StringComparison.Ordinal);
            (string? generated, string[] problems) = Run($"namespace N; [Plugin] static class P {{ {source} internal static PhaseResult OnLog() => PhaseResult.Continue; }}");
            Expect.Equal<string>(problems, [], method);
            string flat = string.Join("\n            ", generated!.Split('\n').Select(static l => l.Trim()).Where(static l => l.Length > 0));
            Expect.True(flat.Contains("RunClassConstructor(typeof(global::N.P).TypeHandle);\n            " + call.TrimStart('\n', ' '), StringComparison.Ordinal), $"{method}: {generated}");
        }
    }

    [Test]
    private static void AnotherPlatformGetsNoExports()
    {
        const string Plugin = "[Plugin] static class P { internal static PhaseResult OnLog() => PhaseResult.Continue; }";
        foreach (string platform in (string[])["", "win-x64"])
        {
            Expect.Equal(Run(Plugin, platform).Source, null, $"the source for \"{platform}\"");
            Expect.Equal<string>(Run("class C;", platform).Problems, [], "the problems of a project of tests");
        }
        Expect.Equal<string>(
            [.. Run("[Plugin] static class P;", "win-x64").Problems.Select(static p => p.Split(' ')[1])], ["RZPDK004"], "the problems of a Plugin");
    }

    [Test]
    private static void WhatDoesNotFitIsRefusedWhereItIs()
    {
        const string Log = "internal static PhaseResult OnLog() => PhaseResult.Continue;";
        const string Names = "OnRequestHeaders, OnRequestBody, OnRoute, OnUpstreamRequest, OnUpstreamResponseHeaders, OnUpstreamResponseBody, OnResponse, OnLog, OnChunk";
        const string UnfitClass = "RZPDK003 The Plugin '{0}' must be a static class that is not generic and that the whole project can use";
        const string UnfitPhase = "RZPDK005 The method 'OnLog' of a Phase must be static and not private, take no parameters and return PhaseResult";
        const string UnfitConfigure = "RZPDK006 The method Configure must be the only one of its name, static and not private, take a JsonElement or a ReadOnlySpan<byte>, and return nothing or a bool";
        (string Source, string[] Problems)[] cases =
        [
            ("class C;", ["0 RZPDK001 The project has no Plugin: mark one static class with [Plugin]"]),
            ($"[Plugin] static class A {{ {Log} }}\n[Plugin] static class B {{ {Log} }}\n[Plugin] static class C {{ {Log} }}",
                ["2 RZPDK002 The project has more than one Plugin: 'A' and 'B' are both marked with [Plugin]", "3 RZPDK002 The project has more than one Plugin: 'A' and 'C' are both marked with [Plugin]"]),
            ($"[Plugin]\nclass A {{ {Log} }}", ["2 " + UnfitClass.Replace("{0}", "A", StringComparison.Ordinal)]),
            ($"[Plugin] static class A<T> {{ {Log} }}", ["1 " + UnfitClass.Replace("{0}", "A<T>", StringComparison.Ordinal)]),
            ($"[Plugin] file static class A {{ {Log} }}", ["1 " + UnfitClass.Replace("{0}", "A", StringComparison.Ordinal)]),
            ($"class O {{\n[Plugin] private static class A {{ {Log} }} }}", ["2 " + UnfitClass.Replace("{0}", "O.A", StringComparison.Ordinal)]),
            ($"class O<T> {{\n[Plugin] internal static class A {{ {Log} }} }}", ["2 " + UnfitClass.Replace("{0}", "O<T>.A", StringComparison.Ordinal)]),
            ("[Plugin] static class A {\ninternal static void Run() { } }", ["1 RZPDK004 The Plugin 'A' has no method that is named as a Phase: " + Names]),
            ("[Plugin] static class A {\n\nstatic PhaseResult OnLog() => PhaseResult.Continue; }", ["3 " + UnfitPhase]),
            ("[Plugin] static class A {\ninternal static int OnLog() => 0; }", ["2 " + UnfitPhase]),
            ("[Plugin] static class A {\ninternal static PhaseResult OnLog(int a) => PhaseResult.Continue; }", ["2 " + UnfitPhase]),
            ("[Plugin] static class A {\ninternal static PhaseResult OnLog<T>() => PhaseResult.Continue; }", ["2 " + UnfitPhase]),
            ($"[Plugin] static class A {{ {Log}\nstatic void Configure(JsonElement c) {{ }} }}", ["2 " + UnfitConfigure]),
            ($"[Plugin] static class A {{ {Log}\ninternal static void Configure() {{ }} }}", ["2 " + UnfitConfigure]),
            ($"[Plugin] static class A {{ {Log}\ninternal static void Configure(string c) {{ }} }}", ["2 " + UnfitConfigure]),
            ($"[Plugin] static class A {{ {Log}\ninternal static void Configure(in JsonElement c) {{ }} }}", ["2 " + UnfitConfigure]),
            ($"[Plugin] static class A {{ {Log}\ninternal static int Configure(JsonElement c) => 0; }}", ["2 " + UnfitConfigure]),
            ($"[Plugin] static class A {{ {Log}\ninternal static async void Configure(JsonElement c) => await System.Threading.Tasks.Task.Yield(); }}", ["2 " + UnfitConfigure]),
            ($"[Plugin] static class A {{ {Log}\ninternal static void Configure(JsonElement c) {{ }}\ninternal static void Configure(ReadOnlySpan<byte> c) {{ }} }}", ["3 " + UnfitConfigure]),
            ($"[Plugin] static class A {{ {Log}\ninternal static PhaseResult OnRequest() => PhaseResult.Continue; }}",
                ["2 RZPDK007 The method 'OnRequest' returns PhaseResult and has the name of no Phase: make it private, or name it as one of " + Names]),
            ("[Plugin] static class A {\ninternal static int OnLog() => 0;\ninternal static void Configure() { } }", ["2 " + UnfitPhase, "3 " + UnfitConfigure]),
        ];
        foreach ((string source, string[] want) in cases)
        {
            (string? generated, string[] problems) = Run(source);
            Expect.Equal<string>(problems, want, source);
            Expect.Equal(generated, null, $"the source for {source}");
        }
    }

    [Test]
    private static void HelpersMayHaveAnyName()
    {
        (string? source, string[] problems) = Run("""
            public partial class Outer
            {
                [Plugin]
                internal static partial class P
                {
                    internal static PhaseResult OnRequestHeaders() => OnEither(Other());
                    private static PhaseResult OnEither(PhaseResult r) => r;
                    internal static PhaseResult Other() => PhaseResult.Respond;
                    internal static void OnLoaded() { }
                }

                static partial class P
                {
                    protected internal static PhaseResult OnLog() => PhaseResult.Continue;
                }
            }
            """.Replace("protected internal", "public", StringComparison.Ordinal));
        Expect.Equal<string>(problems, [], "the problems");
        Expect.Equal<string>(Exports(source!), ["rz_configure", "rz_on_request_headers", "rz_on_log"], "the exports of both parts");
    }

    [Test]
    private static void AnEditElsewhereWritesNothingAnew()
    {
        CSharpCompilation before = Compile("[Plugin] static class P { internal static PhaseResult OnLog() => PhaseResult.Continue; }");
        CSharpCompilation after = before.AddSyntaxTrees(CSharpSyntaxTree.ParseText("class Other;", path: "Other.cs"));
        GeneratorDriver driver = Driver().RunGenerators(before).RunGenerators(after);
        IEnumerable<IncrementalStepRunReason> reasons = driver.GetRunResult().Results.Single().TrackedOutputSteps
            .SelectMany(static step => step.Value).SelectMany(static run => run.Outputs).Select(static output => output.Reason);
        Expect.True(reasons.Any() && reasons.All(static r => r == IncrementalStepRunReason.Cached), $"the outputs were {string.Join(", ", reasons)}");
    }
}
