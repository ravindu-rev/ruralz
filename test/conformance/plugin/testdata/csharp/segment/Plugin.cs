// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using Ruralz.Pdk;

/// <summary>
/// The C# PDK's guest with heap segments of another size, which
/// Directory.Build.props gives its project (test/conformance/plugin).
/// </summary>
[Plugin]
static class SegmentGuest
{
    internal static PhaseResult OnRequestHeaders() => PhaseResult.Continue;
}
