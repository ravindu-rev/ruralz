// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Collections.Generic;
using System.Collections.Immutable;
using System.Linq;
using Microsoft.CodeAnalysis;
using Microsoft.CodeAnalysis.Text;

namespace Ruralz.Pdk.Generators;

/// <summary>How the Plugin takes its config.</summary>
internal enum Config
{
    /// <summary>It has no <c>Configure</c> and accepts every config.</summary>
    None,

    /// <summary>As the JSON text.</summary>
    Text,

    /// <summary>As a <c>JsonElement</c>.</summary>
    Value,
}

/// <summary>
/// What the generator reads of a class marked as the Plugin. It holds no symbol
/// and no syntax, so an equal one tells the compiler that nothing changed.
/// </summary>
/// <param name="Name">The name as the generated code writes it.</param>
/// <param name="Title">The name as a message shows it.</param>
/// <param name="Place">Where the class is declared.</param>
/// <param name="Config">How it takes its config.</param>
/// <param name="Refuses">Whether its <c>Configure</c> returns whether it accepts the config.</param>
/// <param name="Phases">The methods of its Phases, in the order of the request lifecycle.</param>
/// <param name="Problems">What does not fit.</param>
internal sealed record PluginClass(
    string Name,
    string Title,
    Place Place,
    Config Config,
    bool Refuses,
    Values<string> Phases,
    Values<Finding> Problems)
{
    private const string Result = "Ruralz.Pdk.PhaseResult";
    private const string Element = "System.Text.Json.JsonElement";
    private const string Bytes = "System.ReadOnlySpan<byte>";

    /// <summary>Reads the class <paramref name="type"/>.</summary>
    internal static PluginClass Read(INamedTypeSymbol type, Location location)
    {
        Place place = Place.Of(location);
        string title = type.ToDisplayString();
        List<Finding> problems = [];
        if (!type.IsStatic || !Usable(type))
        {
            problems.Add(new Finding(nameof(Generators.Problems.UnfitClass), place, new Values<string>([title])));
        }

        List<string> phases = [];
        ImmutableArray<IMethodSymbol> methods = [.. type.GetMembers().OfType<IMethodSymbol>().Where(m => m.MethodKind == MethodKind.Ordinary)];
        foreach (IMethodSymbol m in methods)
        {
            bool named = Phase.All.Any(p => p.Method == m.Name);
            Finding At(string problem) => new(problem, Place.Of(m.Locations[0]), new Values<string>([m.Name]));
            if (named && !(Callable(m) && m.Parameters.IsEmpty && m.ReturnType.ToDisplayString() == Result))
            {
                problems.Add(At(nameof(Generators.Problems.UnfitPhase)));
            }
            else if (named)
            {
                phases.Add(m.Name);
            }
            else if (Callable(m) && m.Name.StartsWith("On", StringComparison.Ordinal) && m.ReturnType.ToDisplayString() == Result)
            {
                problems.Add(At(nameof(Generators.Problems.UnknownPhase)));
            }
        }
        if (phases.Count == 0 && problems.Count == 0)
        {
            problems.Add(new Finding(nameof(Generators.Problems.NoPhase), place, new Values<string>([title])));
        }

        Config config = Config.None;
        bool refuses = false;
        ImmutableArray<IMethodSymbol> configures = [.. methods.Where(m => m.Name == "Configure")];
        if (configures.Length > 0)
        {
            IMethodSymbol m = configures[0];
            string? parameter = m.Parameters is [{ RefKind: RefKind.None } p] ? p.Type.ToDisplayString() : null;
            config = parameter switch { Element => Config.Value, Bytes => Config.Text, _ => Config.None };
            refuses = m.ReturnType.SpecialType == SpecialType.System_Boolean;
            if (configures.Length > 1 || !Callable(m) || config == Config.None || !(refuses || m.ReturnsVoid) || m.IsAsync)
            {
                problems.Add(new Finding(nameof(Generators.Problems.UnfitConfigure), Place.Of(configures[^1].Locations[0]), new Values<string>([])));
            }
        }
        return new PluginClass(
            type.ToDisplayString(SymbolDisplayFormat.FullyQualifiedFormat),
            title,
            place,
            config,
            refuses,
            new Values<string>([.. Phase.All.Select(p => p.Method).Where(phases.Contains)]),
            new Values<Finding>([.. problems]));
    }

    /// <summary>Whether the generated code can name the class.</summary>
    private static bool Usable(INamedTypeSymbol type)
    {
        for (INamedTypeSymbol? t = type; t is not null; t = t.ContainingType)
        {
            if (t.IsGenericType || t.IsFileLocal || t.DeclaredAccessibility is Accessibility.Private or Accessibility.Protected or Accessibility.ProtectedAndInternal)
            {
                return false;
            }
        }
        return true;
    }

    /// <summary>Whether the generated code can call the method.</summary>
    private static bool Callable(IMethodSymbol m) =>
        m.IsStatic && !m.IsGenericMethod && m.DeclaredAccessibility is Accessibility.Public or Accessibility.Internal or Accessibility.ProtectedOrInternal;
}

/// <summary>One problem of a class.</summary>
/// <param name="Problem">The name of the <see cref="Problems"/> field.</param>
/// <param name="Place">Where it is.</param>
/// <param name="Arguments">What its message names.</param>
internal sealed record Finding(string Problem, Place Place, Values<string> Arguments);

/// <summary>A place in a source file.</summary>
/// <param name="File">The path of the file.</param>
/// <param name="Span">The characters.</param>
/// <param name="Lines">Their lines.</param>
internal sealed record Place(string File, TextSpan Span, LinePositionSpan Lines)
{
    internal static Place Of(Location location)
    {
        FileLinePositionSpan lines = location.GetLineSpan();
        return new Place(lines.Path, location.SourceSpan, lines.Span);
    }

    internal Location ToLocation() => Location.Create(File, Span, Lines);
}

/// <summary>A list that is equal to one with equal values.</summary>
/// <param name="items">The values.</param>
internal readonly struct Values<T>(ImmutableArray<T> items) : IEquatable<Values<T>>
{
    internal ImmutableArray<T> Items { get; } = items;

    public bool Equals(Values<T> other) => Items.SequenceEqual(other.Items);

    public override bool Equals(object? obj) => obj is Values<T> other && Equals(other);

    public override int GetHashCode()
    {
        HashCode hash = default;
        foreach (T item in Items)
        {
            hash.Add(item);
        }
        return hash.ToHashCode();
    }
}
