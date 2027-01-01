// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System.Collections.Generic;
using System.Text;

namespace Ruralz.Pdk.Generators;

/// <summary>
/// A Phase of the request lifecycle that a Plugin implements with a method.
/// </summary>
/// <param name="Method">The name of the method, such as <c>OnRequestHeaders</c>.</param>
internal sealed record Phase(string Method)
{
    /// <summary>The Phases in the order of the request lifecycle.</summary>
    internal static readonly IReadOnlyList<Phase> All =
    [
        new("OnRequestHeaders"),
        new("OnRequestBody"),
        new("OnRoute"),
        new("OnUpstreamRequest"),
        new("OnUpstreamResponseHeaders"),
        new("OnUpstreamResponseBody"),
        new("OnResponse"),
        new("OnLog"),
        new("OnChunk"),
    ];

    /// <summary>The name of the Phase in a config, such as <c>onRequestHeaders</c>.</summary>
    internal string Name => char.ToLowerInvariant(Method[0]) + Method[1..];

    /// <summary>
    /// The export of the Phase, <c>rz_</c> and its name in snake case, such as
    /// <c>rz_on_request_headers</c>.
    /// </summary>
    internal string Export
    {
        get
        {
            StringBuilder export = new("rz");
            foreach (char c in Method)
            {
                if (char.IsAsciiLetterUpper(c))
                {
                    export.Append('_');
                }
                export.Append(char.ToLowerInvariant(c));
            }
            return export.ToString();
        }
    }
}
