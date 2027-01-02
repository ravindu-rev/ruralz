// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Collections.Generic;
using System.Linq;
using System.Text;

namespace Ruralz.Pdk.Tests;

/// <summary>The typed calls of <see cref="Host"/> and <see cref="Key"/>.</summary>
internal static class HostTests
{
    /// <summary>A call, and what the host gets for it.</summary>
    private static (Action Call, string Want)[] Calls() =>
    [
        (static () => Host.Log(Level.Warn, "late"), "log(2, \"late\")"),
        (static () => Host.Log(Level.Debug, "late"u8), "log(0, \"late\")"),
        (static () => Host.GetUnixTimeNanoseconds(), "clock_now()"),
        (static () => Host.GetRandomBytes(5), "random_bytes(5)"),
        (static () => Host.FillRandomBytes(new byte[6]), "random_bytes(6)"),
        (static () => Host.GetRequestInfo(RequestInfoField.Path), "request_info(3, 256)"),
        (static () => Host.GetRequestHeader("x-a"), "request_header_get(\"x-a\", 256)"),
        (static () => Host.GetRequestHeaderBytes("x-a"), "request_header_get(\"x-a\", 256)"),
        (static () => Host.GetRequestHeaders(), "request_headers_list(1024)"),
        (static () => Host.GetRequestHeadersBytes(), "request_headers_list(1024)"),
        (static () => Host.SetRequestHeader("x-a", "1"), "request_header_set(\"x-a\", \"1\")"),
        (static () => Host.SetRequestHeader("x-a", "1"u8), "request_header_set(\"x-a\", \"1\")"),
        (static () => Host.RemoveRequestHeader("x-a"), "request_header_remove(\"x-a\")"),
        (static () => Host.ReadRequestBody(1L << 40, []), "request_body_read(1099511627776, 0)"),
        (static () => Host.GetRequestBody(), "request_body_read(0, 4096)"),
        (static () => Host.ReplaceRequestBody("body"), "request_body_replace(\"body\")"),
        (static () => Host.ReplaceRequestBody("body"u8), "request_body_replace(\"body\")"),
        (static () => Host.GetConsumerInfo(ConsumerInfoField.Claims), "consumer_info(4, 256)"),
        (static () => Host.GetResponseHeader("x-a"), "response_header_get(\"x-a\", 256)"),
        (static () => Host.GetResponseHeaderBytes("x-a"), "response_header_get(\"x-a\", 256)"),
        (static () => Host.SetResponseHeader("x-a", "1"), "response_header_set(\"x-a\", \"1\")"),
        (static () => Host.SetResponseHeader("x-a", "1"u8), "response_header_set(\"x-a\", \"1\")"),
        (static () => Host.ReadResponseBody(7, new byte[3]), "response_body_read(7, 3)"),
        (static () => Host.GetResponseBody(), "response_body_read(0, 4096)"),
        (static () => Host.ReplaceResponseBody("body"), "response_body_replace(\"body\")"),
        (static () => Host.ReplaceResponseBody("body"u8), "response_body_replace(\"body\")"),
        (static () => Host.SendResponse(403, "no"), "response_send(403, \"no\")"),
        (static () => Host.SendResponse(403, "no"u8), "response_send(403, \"no\")"),
        (static () => Host.SendResponse(204), "response_send(204, \"\")"),
        (static () => Host.ReadChunk(new byte[3], out _), "chunk_read(3)"),
        (static () => Host.ReadChunk(), "chunk_read(4096)"),
        (static () => Host.ReplaceChunk("data"), "chunk_replace(\"data\")"),
        (static () => Host.ReplaceChunk("data"u8), "chunk_replace(\"data\")"),
        (static () => Host.GetContext("k"), "context_get(\"k\", 256)"),
        (static () => Host.GetContextBytes("k"), "context_get(\"k\", 256)"),
        (static () => Host.SetContext("k", "v"), "context_set(\"k\", \"v\")"),
        (static () => Host.SetContext("k", "v"u8), "context_set(\"k\", \"v\")"),
        (static () => Host.GetState("k"), "state_get(\"k\", 256)"),
        (static () => Host.IncrementState("k", -3, TimeSpan.FromMinutes(1)), "state_incr(\"k\", -3, 60000)"),
        (static () => Host.AddMetric("m", -2), "metric_add(\"m\", -2)"),
        (static () => Host.ComputeDigest(Alg.Sha384, "in"u8), "crypto_digest(2, \"in\", 256)"),
        (static () => Host.ComputeHmac(Alg.Sha512, "key"u8, "in"u8), "crypto_hmac(3, \"key\", \"in\", 256)"),
        (static () => new Key(9).Sign("in"u8), "crypto_key_sign(9, \"in\", 256)"),
        (static () => new Key(9).Verify("in"u8, "sig"u8), "crypto_key_verify(9, \"in\", \"sig\")"),
        (static () => new Key(9).ComputeHmac("in"u8), "crypto_key_hmac(9, \"in\", 256)"),
    ];

    /// <summary>The calls that return a value of the host as text, and the Host Function of each.</summary>
    private static (Func<string?> Call, string Function)[] Texts() =>
    [
        (static () => Host.GetRequestInfo(RequestInfoField.Host), "request_info"),
        (static () => Host.GetRequestHeader("n"), "request_header_get"),
        (static () => Host.GetConsumerInfo(ConsumerInfoField.Name), "consumer_info"),
        (static () => Host.GetResponseHeader("n"), "response_header_get"),
        (static () => Host.GetContext("n"), "context_get"),
        (static () => Host.GetState("n"), "state_get"),
    ];

    /// <summary>The calls that return a value of the host as bytes, and the Host Function of each.</summary>
    private static (Func<byte[]?> Call, string Function)[] Bytes() =>
    [
        (static () => Host.GetRequestHeaderBytes("n"), "request_header_get"),
        (static () => Host.GetResponseHeaderBytes("n"), "response_header_get"),
        (static () => Host.GetContextBytes("n"), "context_get"),
        (static () => Host.ComputeDigest(Alg.Sha256, []), "crypto_digest"),
        (static () => Host.ComputeHmac(Alg.Sha256, [], []), "crypto_hmac"),
        (static () => new Key(1).Sign([]), "crypto_key_sign"),
        (static () => new Key(1).ComputeHmac([]), "crypto_key_hmac"),
    ];

    private static byte[] Sample(int length) => [.. Enumerable.Range(0, length).Select(static i => (byte)('a' + i % 26))];

    private static string FunctionOf(string call) => call[..call.IndexOf('(', StringComparison.Ordinal)];

    [Test]
    private static void HostFunctionsGetTheirArguments()
    {
        foreach ((Action call, string want) in Calls())
        {
            FakeHost.Reset();
            call();
            Expect.Equal(FakeHost.Calls[0], want, "the call");
        }
        string[] called = [.. Calls().Select(static c => FunctionOf(c.Want)).Distinct().Order(StringComparer.Ordinal)];
        string[] all = [.. typeof(Imports).GetMethods(System.Reflection.BindingFlags.Static | System.Reflection.BindingFlags.NonPublic | System.Reflection.BindingFlags.DeclaredOnly)
            .Select(static m => m.Name).Order(StringComparer.Ordinal)];
        Expect.Equal<string>(called, all, "the Host Functions that a typed call reaches");
    }

    [Test]
    private static void HostFunctionsReturnTheirValues()
    {
        foreach ((Func<string?> call, string function) in Texts())
        {
            FakeHost.Values[function] = "größe"u8.ToArray();
            Expect.Equal(call(), "größe", function);
        }
        foreach ((Func<byte[]?> call, string function) in Bytes())
        {
            FakeHost.Values[function] = [0, 255, 7];
            Expect.Equal<byte>(call(), [0, 255, 7], function);
        }
        Expect.Equal(Host.GetUnixTimeNanoseconds(), 1_798_761_600_123_456_789, "clock_now");
        Expect.Equal<byte>(Host.GetRandomBytes(3), [7, 7, 7], "random_bytes");
        Expect.Equal(Host.IncrementState("k", 2, TimeSpan.Zero), 44, "state_incr");
        Expect.True(new Key(1).Verify([], []), "an accepted signature does not verify");
    }

    [Test]
    private static void AbsentValuesAreNull()
    {
        foreach ((Func<string?> call, string function) in Texts().Where(static t => t.Function != "request_info"))
        {
            FakeHost.Results[function] = (int)Err.Absent;
            Expect.Equal(call(), null, function);
        }
        foreach ((Func<byte[]?> call, string function) in Bytes().Take(3))
        {
            FakeHost.Results[function] = (int)Err.Absent;
            Expect.Equal(call(), null, function);
        }
        FakeHost.Values.Clear();
        FakeHost.Results.Clear();
        Expect.Equal(Host.GetRequestHeader("empty"), "", "a header without a value");
    }

    [Test]
    private static void ErrorsOfTheHostThrow()
    {
        (Err Code, bool Sticky, string Text)[] errors =
        [
            (Err.Absent, false, "absent"),
            (Err.Phase, true, "not valid in this Phase"),
            (Err.Budget, true, "budget exhausted"),
            (Err.Limit, false, "limit reached"),
            (Err.Unavailable, false, "unavailable"),
            (Err.Invalid, false, "invalid argument"),
            (Err.Denied, true, "Capability not granted"),
            ((Err)(-99), false, "unknown error"),
        ];
        string[] absent = ["request_header_get", "consumer_info", "response_header_get", "context_get", "state_get"];
        foreach ((Action call, string want) in Calls())
        {
            string function = FunctionOf(want);
            foreach ((Err code, bool sticky, string text) in errors)
            {
                if ((code == Err.Absent && absent.Contains(function)) || (code == Err.Invalid && function == "crypto_key_verify"))
                {
                    continue;
                }
                FakeHost.Reset();
                FakeHost.Results[function] = (int)code;
                HostException error = Expect.Throws<HostException>(call, $"{function} with {code}");
                Expect.Equal(error.Code, code, "the code");
                Expect.Equal(error.HostFunction, function, "the Host Function");
                Expect.Equal(error.IsSticky, sticky, $"whether {code} is sticky");
                Expect.Equal(error.Message, $"{function}: {text}", "the message");
            }
        }
    }

    [Test]
    private static void ASignatureThatTheKeyDidNotMakeDoesNotVerify()
    {
        FakeHost.Results["crypto_key_verify"] = (int)Err.Invalid;
        Expect.True(!new Key(1).Verify("in"u8, "other"u8), "a refused signature verifies");
    }

    [Test]
    private static void AValueLongerThanTheBufferIsReadAgain()
    {
        foreach (int length in (int[])[0, 1, 255, 256, 257, 5000])
        {
            byte[] value = Sample(length);
            string[] capacities = length > 256 ? ["256", $"{length}"] : ["256"];
            foreach ((Func<string?> call, string function) in Texts())
            {
                FakeHost.Reset();
                FakeHost.Values[function] = value;
                Expect.Equal(call(), Encoding.Latin1.GetString(value), function);
                Expect.Equal<string>([.. FakeHost.Calls.Select(Capacity)], capacities, $"the capacities for {length} bytes of {function}");
            }
            foreach ((Func<byte[]?> call, string function) in Bytes())
            {
                FakeHost.Reset();
                FakeHost.Values[function] = value;
                Expect.Equal<byte>(call(), value, function);
                Expect.Equal<string>([.. FakeHost.Calls.Select(Capacity)], capacities, $"the capacities for {length} bytes of {function}");
            }
        }
        static string Capacity(string call) => call[(call.LastIndexOfAny([' ', '(']) + 1)..^1];
    }

    [Test]
    private static void WhatTheHostWroteIsZeroed()
    {
        foreach (int length in (int[])[6, 256, 300])
        {
            byte[] value = Sample(length);
            foreach ((Func<string?> call, string function) in Texts())
            {
                FakeHost.Reset();
                FakeHost.Values[function] = value;
                _ = call();
                Expect.True(FakeHost.HasZeroed(value), $"{length} bytes of {function} stay in memory");
            }
            foreach ((Func<byte[]?> call, string function) in Bytes())
            {
                FakeHost.Reset();
                FakeHost.Values[function] = value;
                byte[]? got = call();
                // A longer value is read into the array that the caller gets.
                Expect.Equal(FakeHost.HasZeroed(value), length <= 256, $"whether {length} bytes of {function} are zeroed");
                Expect.Equal<byte>(got, value, function);
            }
        }
        byte[] list = [.. Field("a"), .. Field("secret")];
        FakeHost.Values["request_headers_list"] = list;
        foreach (Action call in (Action[])[static () => Host.GetRequestHeaders(), static () => Host.GetRequestHeadersBytes()])
        {
            FakeHost.Zeroed.Clear();
            call();
            Expect.True(FakeHost.HasZeroed(list), "a list of headers stays in memory");
        }
    }

    /// <summary>The ways to read what comes in parts, and the Host Function of each.</summary>
    private static (Func<byte[]> Call, string Function)[] Bodies() =>
    [
        (static () => Host.GetRequestBody(), "request_body_read"),
        (static () => Host.GetResponseBody(), "response_body_read"),
        (static () => Host.ReadChunk().Data, "chunk_read"),
    ];

    [Test]
    private static void BodiesAreReadWhole()
    {
        foreach ((Func<byte[]> call, string function) in Bodies())
        {
            foreach ((int length, int limit) in ((int, int)[])[(0, 1000), (1, 1000), (4095, 4096), (4096, 4096), (4097, 4096), (200_000, 1 << 20), (9000, 1000)])
            {
                FakeHost.Reset();
                FakeHost.ReadLimit = limit;
                byte[] body = Sample(length);
                FakeHost.Values[function] = body;
                Expect.Equal<byte>(call(), body, $"{function} of {length} bytes");
                byte[] zeroed = [.. FakeHost.Zeroed.SelectMany(static part => part)];
                Expect.Equal<byte>(zeroed.AsSpan(0, length), body, $"what {function} zeroed");
                Expect.True(FakeHost.Zeroed.All(static part => part.Length <= Body.LargestPart), $"{function} read into a part longer than {Body.LargestPart}");
            }
        }
    }

    [Test]
    private static void ABodyThatFailsHalfWayIsZeroed()
    {
        byte[] body = Sample(5000);
        foreach ((Func<byte[]> call, string function) in Bodies())
        {
            FakeHost.Reset();
            FakeHost.Values[function] = body;
            FakeHost.FailAfter = (function, 2);
            _ = Expect.Throws<HostException>(() => call(), function);
            byte[] zeroed = [.. FakeHost.Zeroed.SelectMany(static part => part)];
            Expect.Equal<byte>(zeroed.AsSpan(0, body.Length), body, $"what {function} zeroed");
        }
    }

    [Test]
    private static void BodiesAreReadFromAnOffset()
    {
        FakeHost.Values["request_body_read"] = "0123456789"u8.ToArray();
        byte[] buffer = new byte[4];
        Expect.Equal(Host.ReadRequestBody(8, buffer), 2, "the bytes read at the end");
        Expect.Equal<byte>(buffer, [(byte)'8', (byte)'9', 0, 0], "the buffer");
        Expect.Equal(Host.ReadRequestBody(10, buffer), 0, "the bytes read past the end");
    }

    [Test]
    private static void ChunksTellTheirDirection()
    {
        foreach (Direction way in (Direction[])[Direction.ClientToUpstream, Direction.UpstreamToClient])
        {
            FakeHost.Reset();
            FakeHost.Way = way;
            FakeHost.Values["chunk_read"] = "data"u8.ToArray();
            Chunk chunk = Host.ReadChunk();
            Expect.Equal(chunk.Direction, way, "the direction of a whole chunk");
            Expect.Equal<byte>(chunk.Data, "data"u8, "the chunk");
            byte[] buffer = new byte[2];
            Expect.Equal(Host.ReadChunk(buffer, out Direction part), 0, "the bytes read past the end");
            Expect.Equal(part, way, "the direction of a part");
        }
        Expect.Equal(Host.ReadChunk().Data.Length, 0, "the rest of a chunk that was read");
    }

    private static byte[] Field(ReadOnlySpan<byte> text) => [.. BitConverter.GetBytes(text.Length), .. text];

    private static byte[] Field(string text) => Field(Encoding.UTF8.GetBytes(text));

    [Test]
    private static void HeaderListsAreDecoded()
    {
        List<byte> list = [.. Field("cookie"), .. Field("a=1"), .. Field("cookie"), .. Field(""), .. Field("x-raw"), .. Field([0xff, 0x41])];
        for (int i = 0; i < 40; i++)
        {
            list.AddRange(Field($"x-{i}"));
            list.AddRange(Field(new string('v', i)));
        }
        FakeHost.Values["request_headers_list"] = [.. list];
        Header[] headers = Host.GetRequestHeaders();
        HeaderBytes[] raw = Host.GetRequestHeadersBytes();
        Expect.Equal(headers.Length, 43, "the headers");
        Expect.Equal(raw.Length, 43, "the headers as bytes");
        Expect.Equal<Header>(headers.AsSpan(0, 3), [new("cookie", "a=1"), new("cookie", ""), new("x-raw", "\ufffdA")], "the first headers");
        Expect.Equal(raw[2].Name, "x-raw", "the name of a header as bytes");
        Expect.Equal<byte>(raw[2].Value, [0xff, 0x41], "the value of a header as bytes");
        Expect.Equal(headers[42], new Header("x-39", new string('v', 39)), "the last header");
    }

    [Test]
    private static void AMalformedHeaderListThrows()
    {
        foreach (byte[] list in (byte[][])[[1, 0, 0], Field("name"), [.. Field("name"), 1, 0, 0, 0], [0xff, 0xff, 0xff, 0xff, 0x41, 0x41]])
        {
            FakeHost.Values["request_headers_list"] = list;
            _ = Expect.Throws<InvalidOperationException>(static () => Host.GetRequestHeaders(), "the list as text");
            _ = Expect.Throws<InvalidOperationException>(static () => Host.GetRequestHeadersBytes(), "the list as bytes");
        }
    }

    [Test]
    private static void TextIsUtf8()
    {
        Host.SetRequestHeader("x-a", "\ud83d\ude00 \ud83d");
        Expect.Equal(FakeHost.Calls[0], "request_header_set(\"x-a\", \"" + Encoding.Latin1.GetString("\ud83d\ude00 \ufffd"u8) + "\")", "a lone surrogate");
        FakeHost.Values["request_header_get"] = [0x41, 0xff, 0x42];
        Expect.Equal(Host.GetRequestHeader("x-a"), "A\ufffdB", "a byte that is not UTF-8");
        Expect.Equal<byte>(Host.GetRequestHeaderBytes("x-a"), [0x41, 0xff, 0x42], "the same value as bytes");
    }

    [Test]
    private static void ArgumentsOfAnyLengthReachTheHost()
    {
        foreach (int length in (int[])[0, 255, 256, 257, 100_000])
        {
            FakeHost.Reset();
            string text = new('n', length);
            Host.SetContext(text, text);
            Expect.Equal(FakeHost.Calls[0], $"context_set(\"{text}\", \"{text}\")", $"{length} characters");
        }
    }

    [Test]
    private static void AnExpiryIsInWholeMilliseconds()
    {
        foreach ((TimeSpan ttl, long want) in ((TimeSpan, long)[])[
            (TimeSpan.FromSeconds(1.5), 1500), (TimeSpan.FromTicks(9_999), 0), (TimeSpan.FromTicks(19_999), 1),
            (TimeSpan.Zero, 0), (TimeSpan.FromMilliseconds(-1), -1), (TimeSpan.MaxValue, 922_337_203_685_477)])
        {
            FakeHost.Reset();
            _ = Host.IncrementState("k", 1, ttl);
            Expect.Equal(FakeHost.Calls[0], $"state_incr(\"k\", 1, {want})", $"the expiry {ttl}");
        }
    }

    [Test]
    private static void WrongArgumentsDoNotReachTheHost()
    {
        foreach (Action call in (Action[])[
            static () => Host.Log(Level.Info, (string)null!), static () => Host.GetRequestHeader(null!),
            static () => Host.SetRequestHeader("n", (string)null!), static () => Host.SetRequestHeader(null!, "v"),
            static () => Host.SendResponse(200, (string)null!), static () => Host.GetState(null!)])
        {
            _ = Expect.Throws<ArgumentNullException>(call, "null");
        }
        _ = Expect.Throws<ArgumentOutOfRangeException>(static () => Host.GetRandomBytes(-1), "a negative length");
        Expect.Equal(FakeHost.Calls.Count, 0, "the calls of the host");
    }

    [Test]
    private static void KeysAreEqualByTheirHandle()
    {
        Key key = new(3);
        Expect.Equal(key.Handle, 3, "the handle");
        Expect.True(key == new Key(3) && key.Equals((object)new Key(3)) && key.GetHashCode() == new Key(3).GetHashCode(), "the same key differs");
        Expect.True(key != new Key(4) && !key.Equals("3"), "another key is the same");
    }
}
