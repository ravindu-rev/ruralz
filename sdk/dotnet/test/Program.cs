// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Linq;
using System.Reflection;

namespace Ruralz.Pdk.Tests;

/// <summary>Marks a method that is a test, which fails when it throws.</summary>
[AttributeUsage(AttributeTargets.Method)]
internal sealed class TestAttribute : Attribute;

/// <summary>What a test throws for a value it did not expect.</summary>
/// <param name="message">What it got and what it wanted.</param>
internal sealed class TestException(string message) : Exception(message);

internal static class Program
{
    /// <summary>
    /// Runs every test, or those whose name holds the first argument, one after
    /// another: they share the host. Returns 1 when one fails or none runs.
    /// </summary>
    private static int Main(string[] args)
    {
        string only = args.Length > 0 ? args[0] : "";
        int passed = 0;
        int failed = 0;
        foreach (MethodInfo test in typeof(Program).Assembly.GetTypes()
            .OrderBy(t => t.Name, StringComparer.Ordinal)
            .SelectMany(t => t.GetMethods(BindingFlags.Static | BindingFlags.NonPublic | BindingFlags.DeclaredOnly))
            .Where(m => m.GetCustomAttribute<TestAttribute>() is not null))
        {
            string name = test.DeclaringType!.Name + "." + test.Name;
            if (!name.Contains(only, StringComparison.Ordinal))
            {
                continue;
            }
            FakeHost.Reset();
            try
            {
                test.Invoke(null, BindingFlags.DoNotWrapExceptions, null, null, null);
                passed++;
            }
            catch (Exception error)
            {
                failed++;
                Console.Error.WriteLine($"FAIL {name}: {(error is TestException ? error.Message : error)}");
            }
        }
        Console.WriteLine($"{passed} tests passed, {failed} failed");
        return failed == 0 && passed > 0 ? 0 : 1;
    }
}

/// <summary>What a test expects.</summary>
internal static class Expect
{
    internal static void Equal<T>(T got, T want, string what)
    {
        if (!Equals(got, want))
        {
            throw new TestException($"{what}: got {Show(got)}, want {Show(want)}");
        }
    }

    internal static void Equal<T>(ReadOnlySpan<T> got, ReadOnlySpan<T> want, string what)
    {
        if (!got.SequenceEqual(want))
        {
            throw new TestException($"{what}: got {Show(got.ToArray())}, want {Show(want.ToArray())}");
        }
    }

    internal static void True(bool holds, string what)
    {
        if (!holds)
        {
            throw new TestException(what);
        }
    }

    /// <summary>Returns the exception of type <typeparamref name="T"/> that the call throws.</summary>
    internal static T Throws<T>(Action call, string what)
        where T : Exception
    {
        try
        {
            call();
        }
        catch (Exception error)
        {
            return error as T ?? throw new TestException($"{what}: threw {error.GetType()}: {error.Message}, want {typeof(T)}");
        }
        throw new TestException($"{what}: threw nothing, want {typeof(T)}");
    }

    private static string Show<T>(T value) => value switch
    {
        null => "null",
        string text => $"\"{text}\"",
        _ => value.ToString()!,
    };

    private static string Show<T>(T[] values) =>
        $"{values.Length} values [{string.Join(", ", values.Take(40).Select(Show))}{(values.Length > 40 ? ", ..." : "")}]";
}
