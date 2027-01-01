// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Text.Json;

namespace Ruralz.Pdk.Tests;

/// <summary>What the exports of a Plugin return, and when they trap.</summary>
internal static class RuntimeTests
{
    private const string At = "onRequestHeaders";

    private static unsafe int Configure(ReadOnlySpan<byte> config, PluginRuntime.ConfigHandler handler)
    {
        fixed (byte* p = config)
        {
            return PluginRuntime.Configure((nint)p, config.Length, handler);
        }
    }

    /// <summary>Calls a Host Function that fails with <paramref name="code"/>.</summary>
    private static void Fail(Err code)
    {
        FakeHost.Results["request_header_get"] = (int)code;
        _ = Host.GetRequestHeader("x-a");
    }

    /// <summary>Fails as <see cref="Fail"/> does, and catches it.</summary>
    private static void FailAndCatch(Err code)
    {
        try
        {
            Fail(code);
        }
        catch (HostException)
        {
        }
    }

    private static class Broken
    {
        internal static readonly int Value = int.Parse("x", System.Globalization.CultureInfo.InvariantCulture);
    }

    private sealed class MuteException : Exception
    {
        public override string Message => throw new InvalidOperationException();
    }

    [Test]
    private static void ConfigureTellsWhetherThePluginAccepts()
    {
        string got = "";
        int result = Configure("{\"a\":1}"u8, config =>
        {
            got = System.Text.Encoding.UTF8.GetString(config);
            return true;
        });
        Expect.Equal(result, 0, "the result of an accepted config");
        Expect.Equal(got, "{\"a\":1}", "the config");
        Expect.Equal(Configure("{}"u8, static _ => false), 1, "the result of a refused config");
        Expect.Equal(FakeHost.Reports.Count, 0, "the lines of the guest log");
    }

    [Test]
    private static void ConfigureRefusesWhatThrows()
    {
        (PluginRuntime.ConfigHandler Handler, string Line)[] cases =
        [
            (static _ => throw new ArgumentException("no country"), "configure: System.ArgumentException: no country"),
            (static config => PluginRuntime.Parse(config).GetProperty("a").GetBoolean(),
                "configure: System.InvalidOperationException: The requested operation requires an element of type 'Boolean', but the target element has type 'Number'."),
            (static _ => Broken.Value == 0, "configure: System.FormatException: The input string 'x' was not in a correct format."),
            (static _ => throw new MuteException(), $"configure: {typeof(MuteException)}: an exception without a message"),
            (static _ =>
            {
                Fail(Err.Unavailable);
                return true;
            }, "configure: request_header_get: unavailable"),
            (static _ =>
            {
                FailAndCatch(Err.Denied);
                return true;
            }, "configure: request_header_get: Capability not granted"),
        ];
        foreach ((PluginRuntime.ConfigHandler handler, string line) in cases)
        {
            FakeHost.Reset();
            Expect.Equal(Configure("{\"a\":1}"u8, handler), 1, $"the result for {line}");
            Expect.Equal<string>([.. FakeHost.Reports], [line], "the guest log");
        }
    }

    [Test]
    private static void APhaseReturnsTheResultOfItsMethod()
    {
        foreach (PhaseResult want in Enum.GetValues<PhaseResult>())
        {
            Expect.Equal(PluginRuntime.Run(At, () => want), (int)want, "the result");
        }
        Expect.Equal(FakeHost.Reports.Count, 0, "the lines of the guest log");
    }

    [Test]
    private static void AnErrorOfTheHostMakesThePhaseUndecided()
    {
        foreach (Err code in (Err[])[Err.Phase, Err.Budget, Err.Limit, Err.Unavailable, Err.Invalid, Err.Denied])
        {
            FakeHost.Reset();
            int result = PluginRuntime.Run(At, () =>
            {
                Fail(code);
                return PhaseResult.Continue;
            });
            Expect.Equal(result, -1, $"the result after {code}");
            Expect.Equal(FakeHost.Reports.Count, 1, "the lines of the guest log");
            Expect.True(FakeHost.Reports[0].StartsWith("onRequestHeaders: request_header_get: ", StringComparison.Ordinal), FakeHost.Reports[0]);
        }
    }

    [Test]
    private static void OnlyAStickyErrorOutlivesACatch()
    {
        foreach ((Err code, bool sticky) in ((Err, bool)[])[
            (Err.Phase, true), (Err.Budget, true), (Err.Denied, true), (Err.Limit, false), (Err.Unavailable, false), (Err.Invalid, false)])
        {
            FakeHost.Reset();
            int result = PluginRuntime.Run(At, () =>
            {
                FailAndCatch(code);
                FailAndCatch(Err.Limit);
                return PhaseResult.Respond;
            });
            Expect.Equal(result, sticky ? -1 : 1, $"the result after a caught {code}");
            Expect.Equal(FakeHost.Reports.Count, sticky ? 1 : 0, "the lines of the guest log");
            // The next call starts anew.
            Expect.Equal(PluginRuntime.Run(At, static () => PhaseResult.Continue), 0, "the result of the next call");
        }
    }

    [Test]
    private static void AnyOtherExceptionTraps()
    {
        TrapException trap = Expect.Throws<TrapException>(
            static () => PluginRuntime.Run(At, static () => throw new InvalidOperationException("a bug")), "an exception of the Plugin");
        Expect.Equal(trap.Message, "trap", "the kind of the trap");
        Expect.Equal<string>([.. FakeHost.Reports], ["onRequestHeaders: System.InvalidOperationException: a bug"], "the guest log");
    }

    [Test]
    private static void AHeapThatIsFullTrapsAsTheMemoryLimit()
    {
        foreach (Action call in (Action[])[
            static () => PluginRuntime.Run(At, static () => (PhaseResult)TooMuch().Length),
            static () => Configure("{}"u8, static _ => TooMuch().Length > 0)])
        {
            Expect.Equal(Expect.Throws<TrapException>(call, "a full heap").Message, "out of memory", "the kind of the trap");
        }
        // No array has as many bytes, so the runtime does not even try.
        static byte[] TooMuch() => new byte[int.MaxValue];
    }

    [Test]
    private static void SeedsAreDrawnBeforeTheCodeOfThePlugin()
    {
        _ = Configure("{}"u8, static _ =>
        {
            FakeHost.Calls.Add("the Plugin");
            return true;
        });
        Expect.Equal<string>([.. FakeHost.Calls], ["seeding(1)", "seeding(0)", "the Plugin"], "the order");
    }

    [Test]
    private static void AParsedConfigOutlivesItsText()
    {
        byte[] text = "{\"key\":\"value\"}"u8.ToArray();
        JsonElement config = PluginRuntime.Parse(text);
        text.AsSpan().Clear();
        Expect.Equal(config.GetProperty("key").GetString(), "value", "the value");
    }
}
