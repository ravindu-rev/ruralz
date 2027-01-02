// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System.Text.Json;
using Ruralz.Pdk;

/// <summary>
/// The C# PDK's scaffold guest: the Plugin a new project starts from, which needs
/// no Capability (test/conformance/plugin).
/// </summary>
[Plugin]
static class ScaffoldGuest
{
    internal static bool Configure(JsonElement config) => true;

    internal static PhaseResult OnRequestHeaders() => PhaseResult.Continue;
}
