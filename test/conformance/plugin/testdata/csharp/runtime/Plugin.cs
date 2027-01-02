// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Globalization;
using System.IO;
using System.Runtime.InteropServices;
using System.Security.Cryptography;
using System.Text.Json;
using System.Text.Json.Serialization;
using System.Threading;
using Ruralz.Pdk;

/// <summary>
/// The C# PDK's guest of what .NET's own library finds in the sandbox, and of the
/// ways in which a Plugin fails: the case that a request's <c>x-case</c> header
/// names, or the config while the guest configures. A case is answered with the
/// body of a response, so that the guest needs no Capability for its library
/// (test/conformance/plugin).
/// </summary>
[Plugin]
static class RuntimeGuest
{
    /// <summary>How many calls of the case <c>counts</c> this instance served.</summary>
    static int served;

    /// <summary>Holds what the compiler would leave out were it never used.</summary>
    static object? kept;

    /// <summary>Each reads a class, which the first read initializes.</summary>
    static readonly Func<int>[] classes =
    [
        Locked<byte>.Read, Locked<short>.Read, Locked<int>.Read, Locked<long>.Read,
        Locked<char>.Read, Locked<float>.Read, Locked<double>.Read, Locked<string>.Read,
    ];

    /// <summary>How many of them this instance has initialized.</summary>
    static int initialized;

    internal static bool Configure(ReadOnlySpan<byte> text)
    {
        GuestConfig config = JsonSerializer.Deserialize(text, GuestJson.Default.GuestConfig)!;
        return config.Case is null || Do(config.Case) != "refused";
    }

    internal static PhaseResult OnRequestHeaders()
    {
        Host.SendResponse(200, Do(Host.GetRequestHeader("x-case")));
        return PhaseResult.Respond;
    }

    static string Do(string? name)
    {
        switch (name)
        {
            case "environment":
                return $"{Environment.GetEnvironmentVariables().Count} variables, {Environment.GetCommandLineArgs().Length} arguments";
            case "file":
                try
                {
                    return File.ReadAllText("/etc/hostname");
                }
                catch (IOException error)
                {
                    return error.GetType().Name;
                }
            case "console":
                Console.WriteLine("printed");
                Console.Error.WriteLine("printed as an error");
                return Console.ReadLine() ?? "no input";

            case "wall clock":
                return DateTime.UtcNow.ToString("O", CultureInfo.InvariantCulture);
            case "stopwatch":
                long start = Stopwatch.GetTimestamp();
                return Stopwatch.GetElapsedTime(start).TotalMilliseconds.ToString(CultureInfo.InvariantCulture);
            case "sleep":
                Thread.Sleep(5);
                return "slept";

            case "seeds":
                return $"{"text".GetHashCode()} {new object().GetHashCode()} {Random.Shared.Next()}";
            case "random":
                return new Random().Next().ToString(CultureInfo.InvariantCulture);
            case "guid":
                return Guid.NewGuid().ToString();
            case "cryptographic random":
                return Convert.ToHexString(RandomNumberGenerator.GetBytes(4));

            case "throws":
                throw new InvalidOperationException("boom");
            case "initializer throws":
                return Broken.Text;
            case "loops":
                while (true)
                {
                }
            case "recurses":
                return Deep(1).ToString(CultureInfo.InvariantCulture);
            case "recurses and returns":
                // The memory that a stack of 1 MiB writes into once it is full.
                Marshal.AllocHGlobal(1 << 20);
                int levels = Nested(360_000, "text");
                Console.WriteLine("returned");
                return levels.ToString(CultureInfo.InvariantCulture);
            case "allocates":
                List<string> strings = [];
                kept = strings;
                while (true)
                {
                    strings.Add(new string('x', 1000));
                }
            case "catches":
                try
                {
                    kept = new byte[64 << 20];
                    return "allocated";
                }
                catch (OutOfMemoryException)
                {
                    return "caught";
                }
            case "refuses":
                return "refused";

            case "makes garbage":
                int collections = GC.CollectionCount(0);
                for (int i = 0; i < 60_000; i++)
                {
                    kept = new byte[1000];
                }
                return GC.CollectionCount(0) - collections > 200 ? "many collections" : "few collections";
            case "initializes":
                // Another class in each call, and every one of an earlier call again.
                initialized = Math.Min(initialized + 1, classes.Length);
                int entries = 0;
                foreach (Func<int> read in classes.AsSpan(0, initialized))
                {
                    entries += read();
                }
                return $"{initialized} classes, {entries} entries";
            case "counts":
                // Garbage of 200 KB, with a large array among it.
                kept = new byte[100_000];
                for (int i = 0; i < 100; i++)
                {
                    kept = new string('x', 500);
                }
                return (++served).ToString(CultureInfo.InvariantCulture);
            default:
                return "";
        }
    }

    static int Deep(int depth) => Deep(depth + 1) + depth;

    /// <summary>Calls itself, and keeps a reference of 4 bytes for when the inner call returns.</summary>
    static int Nested(int depth, string text)
    {
        if (depth == 0)
        {
            return 0;
        }
        int inner = Nested(depth - 1, text);
        return text.Length == inner ? inner + 2 : inner + 1;
    }

    /// <summary>A class whose static field has no value to take.</summary>
    static class Broken
    {
        internal static readonly string Text = Fail();

        static string Fail() => throw new InvalidOperationException("no value");
    }

    /// <summary>
    /// A class that takes a lock while it is initialized and when it is read, for
    /// which .NET keeps the thread in a field of the thread, as the class does its
    /// count.
    /// </summary>
    static class Locked<T>
    {
        static readonly object gate = new();
        static readonly Dictionary<int, string> entries = [];

        [ThreadStatic]
        static int count;

        static Locked()
        {
            lock (gate)
            {
                for (int i = 0; i < 100; i++)
                {
                    entries[i] = typeof(T).Name + i;
                    count++;
                }
            }
        }

        internal static int Read()
        {
            lock (gate)
            {
                return entries[count - 1] == typeof(T).Name + "99" ? entries.Count : 0;
            }
        }
    }
}

/// <summary>The config: a case for the guest to do while it configures.</summary>
sealed record GuestConfig(string? Case);

/// <summary>Reads the config with code that the .NET SDK writes, as a module has no reflection to do so.</summary>
[JsonSourceGenerationOptions(PropertyNamingPolicy = JsonKnownNamingPolicy.CamelCase)]
[JsonSerializable(typeof(GuestConfig))]
sealed partial class GuestJson : JsonSerializerContext;
