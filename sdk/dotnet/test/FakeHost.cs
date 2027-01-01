// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Collections.Generic;
using System.Text;

namespace Ruralz.Pdk.Tests
{
    /// <summary>
    /// The host of these tests: it notes every call of a Host Function with its
    /// arguments, and answers with what the test put there, as the ABI says it
    /// (docs/architecture/05-wasm-plugin-system.md "Host Function table").
    /// </summary>
    internal static unsafe class FakeHost
    {
        /// <summary>The calls so far, such as <c>log(1, "line")</c>.</summary>
        internal static readonly List<string> Calls = [];

        /// <summary>The value that a Host Function has, by its name.</summary>
        internal static readonly Dictionary<string, byte[]> Values = [];

        /// <summary>The result of a Host Function that returns no value, and the error of one that does.</summary>
        internal static readonly Dictionary<string, int> Results = [];

        /// <summary>The most bytes that one read of a body or a chunk returns.</summary>
        internal static int ReadLimit { get; set; }

        /// <summary>The direction of the chunk.</summary>
        internal static Direction Way { get; set; }

        /// <summary>What every buffer held that the package zeroed.</summary>
        internal static readonly List<byte[]> Zeroed = [];

        /// <summary>The lines that the package wrote as errors into the guest log.</summary>
        internal static readonly List<string> Reports = [];

        /// <summary>A Host Function and how many of its calls succeed before one fails.</summary>
        internal static (string Function, int Calls) FailAfter { get; set; }

        /// <summary>The bytes of the chunk that are read.</summary>
        private static int chunkRead;

        internal static void Reset()
        {
            Calls.Clear();
            Values.Clear();
            Results.Clear();
            Zeroed.Clear();
            Reports.Clear();
            ReadLimit = int.MaxValue;
            Way = Direction.ClientToUpstream;
            FailAfter = ("", 0);
            chunkRead = 0;
        }

        /// <summary>Notes a call and returns the result that the test gave it, 0 by default.</summary>
        internal static int Take(string function, string arguments)
        {
            Calls.Add($"{function}({arguments})");
            if (function == FailAfter.Function && Calls.Count > FailAfter.Calls)
            {
                return (int)Err.Unavailable;
            }
            return Results.GetValueOrDefault(function);
        }

        /// <summary>
        /// Answers a call that returns a value: its whole length, and its bytes
        /// only where they fit.
        /// </summary>
        internal static int Give(string function, string arguments, byte* o, int c)
        {
            int result = Take(function, arguments.Length > 0 ? $"{arguments}, {c}" : $"{c}");
            if (result < 0)
            {
                return result;
            }
            byte[] value = Values.GetValueOrDefault(function, []);
            if (value.Length <= c)
            {
                value.CopyTo(new Span<byte>(o, c));
            }
            return value.Length;
        }

        /// <summary>Answers a read of a body: as many bytes as fit, 0 at the end.</summary>
        internal static int Read(string function, long offset, byte* o, int c)
        {
            int result = Take(function, $"{offset}, {c}");
            return result < 0 ? result : Part(function, offset, o, c);
        }

        internal static int ReadChunk(byte* o, int c, int* direction)
        {
            int result = Take("chunk_read", $"{c}");
            if (result < 0)
            {
                return result;
            }
            *direction = (int)Way;
            int n = Part("chunk_read", chunkRead, o, c);
            chunkRead += n;
            return n;
        }

        private static int Part(string function, long offset, byte* o, int c)
        {
            ReadOnlySpan<byte> rest = Values.GetValueOrDefault(function, []);
            rest = rest[(int)Math.Min(offset, rest.Length)..];
            int n = Math.Min(Math.Min(rest.Length, c), ReadLimit);
            rest[..n].CopyTo(new Span<byte>(o, c));
            return n;
        }

        /// <summary>The bytes of an argument, as text in quotes.</summary>
        internal static string Text(byte* p, int l) => $"\"{Encoding.Latin1.GetString(new ReadOnlySpan<byte>(p, l))}\"";

        /// <summary>Whether a buffer was zeroed that began with <paramref name="value"/>.</summary>
        internal static bool HasZeroed(ReadOnlySpan<byte> value)
        {
            foreach (byte[] buffer in Zeroed)
            {
                if (buffer.AsSpan().StartsWith(value))
                {
                    return true;
                }
            }
            return false;
        }
    }

    /// <summary>What a trap of the guest is here.</summary>
    /// <param name="what">The kind of the trap.</param>
    internal sealed class TrapException(string what) : Exception(what);
}

// The names of the package's own classes, whose sources the test program leaves out.
namespace Ruralz.Pdk
{
    using Ruralz.Pdk.Tests;

    /// <summary>The Host Functions as src/Ruralz.Pdk/Imports.cs declares them, answered by <see cref="FakeHost"/>.</summary>
    internal static unsafe class Imports
    {
        internal static int log(int level, byte* p, int l) => FakeHost.Take("log", $"{level}, {FakeHost.Text(p, l)}");

        internal static int clock_now(long* at)
        {
            int result = FakeHost.Take("clock_now", "");
            if (result >= 0)
            {
                *at = 1_798_761_600_123_456_789;
            }
            return result;
        }

        internal static int random_bytes(byte* o, int c)
        {
            int result = FakeHost.Take("random_bytes", $"{c}");
            if (result >= 0)
            {
                new Span<byte>(o, c).Fill(7);
            }
            return result;
        }

        internal static int request_info(int field, byte* o, int c) => FakeHost.Give("request_info", $"{field}", o, c);

        internal static int request_header_get(byte* np, int nl, byte* o, int c) =>
            FakeHost.Give("request_header_get", FakeHost.Text(np, nl), o, c);

        internal static int request_headers_list(byte* o, int c) => FakeHost.Give("request_headers_list", "", o, c);

        internal static int request_header_set(byte* np, int nl, byte* vp, int vl) =>
            FakeHost.Take("request_header_set", $"{FakeHost.Text(np, nl)}, {FakeHost.Text(vp, vl)}");

        internal static int request_header_remove(byte* np, int nl) => FakeHost.Take("request_header_remove", FakeHost.Text(np, nl));

        internal static int request_body_read(long offset, byte* o, int c) => FakeHost.Read("request_body_read", offset, o, c);

        internal static int request_body_replace(byte* p, int l) => FakeHost.Take("request_body_replace", FakeHost.Text(p, l));

        internal static int consumer_info(int field, byte* o, int c) => FakeHost.Give("consumer_info", $"{field}", o, c);

        internal static int response_header_get(byte* np, int nl, byte* o, int c) =>
            FakeHost.Give("response_header_get", FakeHost.Text(np, nl), o, c);

        internal static int response_header_set(byte* np, int nl, byte* vp, int vl) =>
            FakeHost.Take("response_header_set", $"{FakeHost.Text(np, nl)}, {FakeHost.Text(vp, vl)}");

        internal static int response_body_read(long offset, byte* o, int c) => FakeHost.Read("response_body_read", offset, o, c);

        internal static int response_body_replace(byte* p, int l) => FakeHost.Take("response_body_replace", FakeHost.Text(p, l));

        internal static int response_send(int status, byte* p, int l) => FakeHost.Take("response_send", $"{status}, {FakeHost.Text(p, l)}");

        internal static int chunk_read(byte* o, int c, int* direction) => FakeHost.ReadChunk(o, c, direction);

        internal static int chunk_replace(byte* p, int l) => FakeHost.Take("chunk_replace", FakeHost.Text(p, l));

        internal static int context_get(byte* kp, int kl, byte* o, int c) => FakeHost.Give("context_get", FakeHost.Text(kp, kl), o, c);

        internal static int context_set(byte* kp, int kl, byte* vp, int vl) =>
            FakeHost.Take("context_set", $"{FakeHost.Text(kp, kl)}, {FakeHost.Text(vp, vl)}");

        internal static int state_get(byte* kp, int kl, byte* o, int c) => FakeHost.Give("state_get", FakeHost.Text(kp, kl), o, c);

        internal static int state_incr(byte* kp, int kl, long delta, long ttlMillis, long* value)
        {
            int result = FakeHost.Take("state_incr", $"{FakeHost.Text(kp, kl)}, {delta}, {ttlMillis}");
            if (result >= 0)
            {
                *value = 42 + delta;
            }
            return result;
        }

        internal static int metric_add(byte* np, int nl, long value) => FakeHost.Take("metric_add", $"{FakeHost.Text(np, nl)}, {value}");

        internal static int crypto_digest(int alg, byte* ip, int il, byte* o, int c) =>
            FakeHost.Give("crypto_digest", $"{alg}, {FakeHost.Text(ip, il)}", o, c);

        internal static int crypto_hmac(int alg, byte* kp, int kl, byte* ip, int il, byte* o, int c) =>
            FakeHost.Give("crypto_hmac", $"{alg}, {FakeHost.Text(kp, kl)}, {FakeHost.Text(ip, il)}", o, c);

        internal static int crypto_key_sign(int key, byte* ip, int il, byte* o, int c) =>
            FakeHost.Give("crypto_key_sign", $"{key}, {FakeHost.Text(ip, il)}", o, c);

        internal static int crypto_key_verify(int key, byte* ip, int il, byte* sp, int sl) =>
            FakeHost.Take("crypto_key_verify", $"{key}, {FakeHost.Text(ip, il)}, {FakeHost.Text(sp, sl)}");

        internal static int crypto_key_hmac(int key, byte* ip, int il, byte* o, int c) =>
            FakeHost.Give("crypto_key_hmac", $"{key}, {FakeHost.Text(ip, il)}", o, c);
    }

    /// <summary>The functions of build/pdk.c, of which the two that trap throw here.</summary>
    internal static unsafe class Native
    {
        internal static void ruralz_pdk_report(byte* p, int l) => FakeHost.Reports.Add(Encoding.UTF8.GetString(p, l));

        internal static void ruralz_pdk_zero(byte* p, nint l)
        {
            Span<byte> buffer = new(p, (int)l);
            FakeHost.Zeroed.Add(buffer.ToArray());
            buffer.Clear();
        }

        internal static void ruralz_pdk_seeding(int on) => FakeHost.Calls.Add($"seeding({on})");

        internal static void ruralz_pdk_trap() => throw new TrapException("trap");

        internal static void ruralz_pdk_out_of_memory() => throw new TrapException("out of memory");
    }
}
