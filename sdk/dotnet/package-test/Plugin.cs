// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using Ruralz.Pdk;

/// <summary>A Plugin that needs each part of the package: the library, the generator and the build files.</summary>
[Plugin]
static class PackagePlugin
{
    internal static PhaseResult OnRequestHeaders()
    {
        Host.Log(Level.Info, "built from the package");
        return PhaseResult.Continue;
    }
}
