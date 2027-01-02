// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System.Linq;
using Microsoft.CodeAnalysis;

namespace Ruralz.Pdk.Generators;

/// <summary>
/// What the generator refuses, each with an ID that
/// docs/architecture/05-wasm-plugin-system.md "C# PDK" lists.
/// </summary>
internal static class Problems
{
    private const string Category = "Ruralz.Pdk";

    internal static readonly DiagnosticDescriptor NoPlugin = Problem(
        "RZPDK001",
        "The project has no Plugin",
        "The project has no Plugin: mark one static class with [Plugin]");

    internal static readonly DiagnosticDescriptor TwoPlugins = Problem(
        "RZPDK002",
        "The project has more than one Plugin",
        "The project has more than one Plugin: '{0}' and '{1}' are both marked with [Plugin]");

    internal static readonly DiagnosticDescriptor UnfitClass = Problem(
        "RZPDK003",
        "The class of the Plugin does not fit",
        "The Plugin '{0}' must be a static class that is not generic and that the whole project can use");

    internal static readonly DiagnosticDescriptor NoPhase = Problem(
        "RZPDK004",
        "The Plugin has no Phase",
        "The Plugin '{0}' has no method that is named as a Phase: " + string.Join(", ", Phase.All.Select(p => p.Method)));

    internal static readonly DiagnosticDescriptor UnfitPhase = Problem(
        "RZPDK005",
        "The method of a Phase does not fit",
        "The method '{0}' of a Phase must be static and not private, take no parameters and return PhaseResult");

    internal static readonly DiagnosticDescriptor UnfitConfigure = Problem(
        "RZPDK006",
        "The method Configure does not fit",
        "The method Configure must be the only one of its name, static and not private, take a JsonElement or a ReadOnlySpan<byte>, and return nothing or a bool");

    internal static readonly DiagnosticDescriptor UnknownPhase = Problem(
        "RZPDK007",
        "A method is named as a Phase that there is not",
        "The method '{0}' returns PhaseResult and has the name of no Phase: make it private, or name it as one of " + string.Join(", ", Phase.All.Select(p => p.Method)));

    private static DiagnosticDescriptor Problem(string id, string title, string message) =>
        new(id, title, message, Category, DiagnosticSeverity.Error, isEnabledByDefault: true);
}
