// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System.Linq;
using Ruralz.Pdk;

/// <summary>
/// The C# PDK's guest with only <c>request.headers.read</c>: it answers CONTINUE
/// when the authorization header is hidden from both header reads, CANNOT_DECIDE
/// when it can read it (test/conformance/plugin).
/// </summary>
[Plugin]
static class HeadersGuest
{
    internal static PhaseResult OnRequestHeaders() =>
        Host.GetRequestHeader("authorization") is not null || Host.GetRequestHeaders().Any(h => h.Name == "authorization")
            ? PhaseResult.CannotDecide
            : PhaseResult.Continue;
}
