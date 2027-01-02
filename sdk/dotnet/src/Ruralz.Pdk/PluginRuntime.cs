// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.ComponentModel;
using System.Text;
using System.Text.Json;

namespace Ruralz.Pdk;

/// <summary>
/// What the exports that the package generates for a <see cref="PluginAttribute"/>
/// class run: not for the code of a Plugin.
/// </summary>
[EditorBrowsable(EditorBrowsableState.Never)]
public static class PluginRuntime
{
    /// <summary>What <c>rz_configure</c> returns for a config the Plugin accepts.</summary>
    private const int Accepted = 0;

    /// <summary>What it returns for one the Plugin refuses.</summary>
    private const int Refused = 1;

    /// <summary>The method that takes the config, by its name in a line of the guest log.</summary>
    private const string ConfigureName = "configure";

    /// <summary>Takes the config, JSON text, and returns whether the Plugin accepts it.</summary>
    /// <param name="config">The text.</param>
    public delegate bool ConfigHandler(ReadOnlySpan<byte> config);

    /// <summary>
    /// Serves <c>rz_configure</c>: an exception the handler throws refuses the
    /// config, after a line in the guest log that tells it.
    /// </summary>
    /// <param name="config">Where the config is.</param>
    /// <param name="length">Its length in bytes.</param>
    /// <param name="handler">The Plugin's handler.</param>
    public static unsafe int Configure(nint config, int length, ConfigHandler handler)
    {
        try
        {
            ArgumentNullException.ThrowIfNull(handler);
            Seed();
            Call.Begin();
            bool accepted = handler(new ReadOnlySpan<byte>((void*)config, length));
            if (Call.Ended is null)
            {
                return accepted ? Accepted : Refused;
            }
            Report(ConfigureName, Call.Ended.Message);
        }
        catch (OutOfMemoryException)
        {
            Native.ruralz_pdk_out_of_memory();
        }
        catch (Exception error)
        {
            Report(ConfigureName, Describe(error));
        }
        return Refused;
    }

    /// <summary>
    /// Has the runtime draw the seeds of its hash tables and of the hash codes of
    /// objects, which it otherwise does when the first is used: then nothing would
    /// tell them from the random bytes that the code of the Plugin asks for.
    /// </summary>
    private static void Seed()
    {
        Native.ruralz_pdk_seeding(1);
        _ = HashCode.Combine(string.Empty, new object());
        Native.ruralz_pdk_seeding(0);
    }

    /// <summary>
    /// Serves the export of a Phase. An error of the host that the handler does
    /// not catch, or a sticky one that it does, makes the Phase return
    /// <see cref="PhaseResult.CannotDecide"/>, after a line in the guest log; any
    /// other exception is a bug of the Plugin, for whose state nothing vouches,
    /// and traps after that line, which discards the instance.
    /// </summary>
    /// <param name="phase">The name of the Phase.</param>
    /// <param name="handler">The Plugin's method.</param>
    public static int Run(string phase, Func<PhaseResult> handler)
    {
        try
        {
            ArgumentNullException.ThrowIfNull(handler);
            Call.Begin();
            PhaseResult result = handler();
            if (Call.Ended is null)
            {
                return (int)result;
            }
            Report(phase, Call.Ended.Message);
        }
        catch (HostException error)
        {
            Report(phase, error.Message);
        }
        catch (OutOfMemoryException)
        {
            Native.ruralz_pdk_out_of_memory();
        }
        catch (Exception error)
        {
            Report(phase, Describe(error));
            Native.ruralz_pdk_trap();
        }
        return (int)PhaseResult.CannotDecide;
    }

    /// <summary>
    /// Returns the config as the value it is. The value has bytes of its own, so
    /// the Plugin may keep it.
    /// </summary>
    /// <param name="config">The text of the config.</param>
    public static JsonElement Parse(ReadOnlySpan<byte> config) =>
        JsonDocument.Parse(config.ToArray().AsMemory()).RootElement;

    /// <summary>Returns what an exception tells: its type and its message.</summary>
    private static string Describe(Exception error)
    {
        // The initializer of the Plugin's static fields hides what it threw.
        while (error is TypeInitializationException { InnerException: { } inner })
        {
            error = inner;
        }
        if (error is HostException)
        {
            return error.Message;
        }
        string message;
        try
        {
            message = error.Message;
        }
        catch (Exception)
        {
            message = "an exception without a message";
        }
        return error.GetType() + ": " + message;
    }

    private static unsafe void Report(string at, string what)
    {
        byte[] line = Encoding.UTF8.GetBytes(at + ": " + what);
        fixed (byte* p = line)
        {
            Native.ruralz_pdk_report(p, line.Length);
        }
    }
}
