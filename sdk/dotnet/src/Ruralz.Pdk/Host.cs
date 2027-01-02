// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;

namespace Ruralz.Pdk;

/// <summary>
/// The Host Functions of Plugin ABI v1, one method each. A method that reads a
/// value which may be absent returns <see langword="null"/> for it; every other
/// error of a Host Function is a <see cref="HostException"/> with the ABI's
/// constant. The remarks name the Capability the Plugin declares for the call.
/// </summary>
/// <remarks>
/// Text is UTF-8: a lone surrogate goes to the host as U+FFFD, and a byte that is
/// not UTF-8 reads as U+FFFD, for which a second method returns the bytes as
/// received. What the host wrote for a call is zeroed once the method returned
/// its value.
/// </remarks>
public static unsafe class Host
{
    /// <summary>Writes one guest log line.</summary>
    /// <param name="level">The level of the line.</param>
    /// <param name="message">Its text.</param>
    /// <remarks>Needs <c>log.write</c>.</remarks>
    public static void Log(Level level, string message)
    {
        Utf8 text = new(message, stackalloc byte[Buffers.Argument]);
        Log(level, text.Bytes);
    }

    /// <inheritdoc cref="Log(Level, string)"/>
    public static void Log(Level level, ReadOnlySpan<byte> message)
    {
        fixed (byte* p = message)
        {
            Call.Check(Imports.log((int)level, p, message.Length), nameof(Imports.log));
        }
    }

    /// <summary>
    /// Returns the host clock in nanoseconds since the Unix epoch.
    /// <see cref="DateTime.UtcNow"/> reads the same clock.
    /// </summary>
    /// <remarks>Needs <c>clock.read</c>.</remarks>
    public static long GetUnixTimeNanoseconds()
    {
        long at = 0;
        Call.Check(Imports.clock_now(&at), nameof(Imports.clock_now));
        return at;
    }

    /// <summary>Returns bytes of the host random source, fit for a secret.</summary>
    /// <param name="length">How many.</param>
    /// <remarks>Needs <c>random.read</c>.</remarks>
    public static byte[] GetRandomBytes(int length)
    {
        ArgumentOutOfRangeException.ThrowIfNegative(length);
        byte[] value = new byte[length];
        FillRandomBytes(value);
        return value;
    }

    /// <summary>Fills a buffer with bytes of the host random source, fit for a secret.</summary>
    /// <param name="destination">The buffer.</param>
    /// <remarks>Needs <c>random.read</c>.</remarks>
    public static void FillRandomBytes(Span<byte> destination)
    {
        fixed (byte* p = destination)
        {
            Call.Check(Imports.random_bytes(p, destination.Length), nameof(Imports.random_bytes));
        }
    }

    /// <summary>Returns one field of the request's metadata.</summary>
    /// <param name="field">The field.</param>
    /// <remarks>Needs <c>request.metadata.read</c>.</remarks>
    public static string GetRequestInfo(RequestInfoField field)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n;
        do
        {
            fixed (byte* o = output.Buffer)
            {
                n = Call.Check(Imports.request_info((int)field, o, output.Capacity), nameof(Imports.request_info));
            }
        }
        while (output.Grow(n));
        return output.ToText(n);
    }

    /// <summary>
    /// Returns a request header, its values joined by a comma and a space;
    /// <see langword="null"/> when the request has none, or when it is a
    /// credential header and the Plugin lacks <c>credentials.read</c>.
    /// </summary>
    /// <param name="name">The name of the header, in any case.</param>
    /// <remarks>Needs <c>request.headers.read</c>.</remarks>
    public static string? GetRequestHeader(string name)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n = ReadRequestHeader(name, ref output);
        return n < 0 ? null : output.ToText(n);
    }

    /// <summary>
    /// Returns a request header as <see cref="GetRequestHeader"/> does, its value
    /// as received.
    /// </summary>
    /// <param name="name">The name of the header, in any case.</param>
    /// <remarks>Needs <c>request.headers.read</c>.</remarks>
    public static byte[]? GetRequestHeaderBytes(string name)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n = ReadRequestHeader(name, ref output);
        return n < 0 ? null : output.ToArray(n);
    }

    private static int ReadRequestHeader(string name, ref Output output)
    {
        Utf8 text = new(name, stackalloc byte[Buffers.Argument]);
        int n;
        do
        {
            fixed (byte* np = text.Bytes, o = output.Buffer)
            {
                n = Call.CheckPresent(Imports.request_header_get(np, text.Length, o, output.Capacity), nameof(Imports.request_header_get));
            }
        }
        while (output.Grow(n));
        return n;
    }

    /// <summary>
    /// Returns every request header field the Plugin may read, names lowercased,
    /// in name order.
    /// </summary>
    /// <remarks>Needs <c>request.headers.read</c>.</remarks>
    public static Header[] GetRequestHeaders()
    {
        Output output = new(stackalloc byte[Buffers.List]);
        int n = ReadRequestHeaders(ref output);
        HeaderList list = new(output.Buffer[..n]);
        Header[] headers = new Header[list.Count()];
        for (int i = 0; i < headers.Length; i++)
        {
            headers[i] = new Header(list.ReadText(), list.ReadText());
        }
        Buffers.Zero(output.Buffer);
        return headers;
    }

    /// <summary>
    /// Returns the fields that <see cref="GetRequestHeaders"/> returns, each value
    /// as received.
    /// </summary>
    /// <remarks>Needs <c>request.headers.read</c>.</remarks>
    public static HeaderBytes[] GetRequestHeadersBytes()
    {
        Output output = new(stackalloc byte[Buffers.List]);
        int n = ReadRequestHeaders(ref output);
        HeaderList list = new(output.Buffer[..n]);
        HeaderBytes[] headers = new HeaderBytes[list.Count()];
        for (int i = 0; i < headers.Length; i++)
        {
            headers[i] = new HeaderBytes(list.ReadText(), list.Read().ToArray());
        }
        Buffers.Zero(output.Buffer);
        return headers;
    }

    private static int ReadRequestHeaders(ref Output output)
    {
        int n;
        do
        {
            fixed (byte* o = output.Buffer)
            {
                n = Call.Check(Imports.request_headers_list(o, output.Capacity), nameof(Imports.request_headers_list));
            }
        }
        while (output.Grow(n));
        return n;
    }

    /// <summary>Sets a request header, in place of every value it has.</summary>
    /// <param name="name">The name of the header.</param>
    /// <param name="value">Its value.</param>
    /// <remarks>Needs <c>request.headers.write</c>.</remarks>
    public static void SetRequestHeader(string name, string value)
    {
        Utf8 text = new(value, stackalloc byte[Buffers.Argument]);
        SetRequestHeader(name, text.Bytes);
    }

    /// <inheritdoc cref="SetRequestHeader(string, string)"/>
    public static void SetRequestHeader(string name, ReadOnlySpan<byte> value)
    {
        Utf8 text = new(name, stackalloc byte[Buffers.Argument]);
        fixed (byte* np = text.Bytes, vp = value)
        {
            Call.Check(Imports.request_header_set(np, text.Length, vp, value.Length), nameof(Imports.request_header_set));
        }
    }

    /// <summary>Removes a request header.</summary>
    /// <param name="name">The name of the header.</param>
    /// <remarks>Needs <c>request.headers.write</c>.</remarks>
    public static void RemoveRequestHeader(string name)
    {
        Utf8 text = new(name, stackalloc byte[Buffers.Argument]);
        fixed (byte* np = text.Bytes)
        {
            Call.Check(Imports.request_header_remove(np, text.Length), nameof(Imports.request_header_remove));
        }
    }

    /// <summary>
    /// Reads the request body from an offset and returns how many bytes it read,
    /// 0 at the end of the body.
    /// </summary>
    /// <param name="offset">Where to read, in bytes from the start of the body.</param>
    /// <param name="destination">Where the bytes go.</param>
    /// <remarks>Needs <c>request.body.read</c>.</remarks>
    public static int ReadRequestBody(long offset, Span<byte> destination) => RequestBody.Read(offset, destination);

    /// <summary>Returns the whole request body.</summary>
    /// <remarks>Needs <c>request.body.read</c>.</remarks>
    public static byte[] GetRequestBody() => Body.ReadToEnd<RequestBody>();

    private readonly struct RequestBody : IBody
    {
        public static int Read(long offset, Span<byte> destination)
        {
            fixed (byte* o = destination)
            {
                return Call.Check(Imports.request_body_read(offset, o, destination.Length), nameof(Imports.request_body_read));
            }
        }
    }

    /// <summary>Replaces the request body.</summary>
    /// <param name="body">The new body.</param>
    /// <remarks>Needs <c>request.body.write</c>.</remarks>
    public static void ReplaceRequestBody(string body)
    {
        Utf8 text = new(body, stackalloc byte[Buffers.Argument]);
        ReplaceRequestBody(text.Bytes);
    }

    /// <inheritdoc cref="ReplaceRequestBody(string)"/>
    public static void ReplaceRequestBody(ReadOnlySpan<byte> body)
    {
        fixed (byte* p = body)
        {
            Call.Check(Imports.request_body_replace(p, body.Length), nameof(Imports.request_body_replace));
        }
    }

    /// <summary>
    /// Returns one field of the matched Consumer; <see langword="null"/> when the
    /// request has none.
    /// </summary>
    /// <param name="field">The field.</param>
    /// <remarks>Needs <c>consumer.read</c>.</remarks>
    public static string? GetConsumerInfo(ConsumerInfoField field)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n;
        do
        {
            fixed (byte* o = output.Buffer)
            {
                n = Call.CheckPresent(Imports.consumer_info((int)field, o, output.Capacity), nameof(Imports.consumer_info));
            }
        }
        while (output.Grow(n));
        return n < 0 ? null : output.ToText(n);
    }

    /// <summary>
    /// Returns a response header, its values joined by a comma and a space;
    /// <see langword="null"/> when the response has none.
    /// </summary>
    /// <param name="name">The name of the header, in any case.</param>
    /// <remarks>Needs <c>response.headers.read</c>.</remarks>
    public static string? GetResponseHeader(string name)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n = ReadResponseHeader(name, ref output);
        return n < 0 ? null : output.ToText(n);
    }

    /// <summary>
    /// Returns a response header as <see cref="GetResponseHeader"/> does, its
    /// value as received.
    /// </summary>
    /// <param name="name">The name of the header, in any case.</param>
    /// <remarks>Needs <c>response.headers.read</c>.</remarks>
    public static byte[]? GetResponseHeaderBytes(string name)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n = ReadResponseHeader(name, ref output);
        return n < 0 ? null : output.ToArray(n);
    }

    private static int ReadResponseHeader(string name, ref Output output)
    {
        Utf8 text = new(name, stackalloc byte[Buffers.Argument]);
        int n;
        do
        {
            fixed (byte* np = text.Bytes, o = output.Buffer)
            {
                n = Call.CheckPresent(Imports.response_header_get(np, text.Length, o, output.Capacity), nameof(Imports.response_header_get));
            }
        }
        while (output.Grow(n));
        return n;
    }

    /// <summary>Sets a response header, in place of every value it has.</summary>
    /// <param name="name">The name of the header.</param>
    /// <param name="value">Its value.</param>
    /// <remarks>Needs <c>response.headers.write</c>.</remarks>
    public static void SetResponseHeader(string name, string value)
    {
        Utf8 text = new(value, stackalloc byte[Buffers.Argument]);
        SetResponseHeader(name, text.Bytes);
    }

    /// <inheritdoc cref="SetResponseHeader(string, string)"/>
    public static void SetResponseHeader(string name, ReadOnlySpan<byte> value)
    {
        Utf8 text = new(name, stackalloc byte[Buffers.Argument]);
        fixed (byte* np = text.Bytes, vp = value)
        {
            Call.Check(Imports.response_header_set(np, text.Length, vp, value.Length), nameof(Imports.response_header_set));
        }
    }

    /// <summary>
    /// Reads the response body from an offset and returns how many bytes it read,
    /// 0 at the end of the body.
    /// </summary>
    /// <param name="offset">Where to read, in bytes from the start of the body.</param>
    /// <param name="destination">Where the bytes go.</param>
    /// <remarks>Needs <c>response.body.read</c>.</remarks>
    public static int ReadResponseBody(long offset, Span<byte> destination) => ResponseBody.Read(offset, destination);

    /// <summary>Returns the whole response body.</summary>
    /// <remarks>Needs <c>response.body.read</c>.</remarks>
    public static byte[] GetResponseBody() => Body.ReadToEnd<ResponseBody>();

    private readonly struct ResponseBody : IBody
    {
        public static int Read(long offset, Span<byte> destination)
        {
            fixed (byte* o = destination)
            {
                return Call.Check(Imports.response_body_read(offset, o, destination.Length), nameof(Imports.response_body_read));
            }
        }
    }

    /// <summary>Replaces the response body.</summary>
    /// <param name="body">The new body.</param>
    /// <remarks>Needs <c>response.body.write</c>.</remarks>
    public static void ReplaceResponseBody(string body)
    {
        Utf8 text = new(body, stackalloc byte[Buffers.Argument]);
        ReplaceResponseBody(text.Bytes);
    }

    /// <inheritdoc cref="ReplaceResponseBody(string)"/>
    public static void ReplaceResponseBody(ReadOnlySpan<byte> body)
    {
        fixed (byte* p = body)
        {
            Call.Check(Imports.response_body_replace(p, body.Length), nameof(Imports.response_body_replace));
        }
    }

    /// <summary>
    /// Sets the response the Phase answers with when it returns
    /// <see cref="PhaseResult.Respond"/>.
    /// </summary>
    /// <param name="status">The status, from 200 to 599.</param>
    /// <param name="body">The body.</param>
    /// <remarks>Needs <c>response.send</c>.</remarks>
    public static void SendResponse(int status, string body = "")
    {
        Utf8 text = new(body, stackalloc byte[Buffers.Argument]);
        SendResponse(status, text.Bytes);
    }

    /// <inheritdoc cref="SendResponse(int, string)"/>
    public static void SendResponse(int status, ReadOnlySpan<byte> body)
    {
        fixed (byte* p = body)
        {
            Call.Check(Imports.response_send(status, p, body.Length), nameof(Imports.response_send));
        }
    }

    /// <summary>
    /// Reads the chunk of the <c>OnChunk</c> call on from the last read and
    /// returns how many bytes it read, 0 at the end of the chunk.
    /// </summary>
    /// <param name="destination">Where the bytes go.</param>
    /// <param name="direction">The way the chunk goes.</param>
    /// <remarks>Needs <c>stream.read</c>.</remarks>
    public static int ReadChunk(Span<byte> destination, out Direction direction)
    {
        int way = 0;
        fixed (byte* o = destination)
        {
            int n = Call.Check(Imports.chunk_read(o, destination.Length, &way), nameof(Imports.chunk_read));
            direction = (Direction)way;
            return n;
        }
    }

    /// <summary>Returns the rest of the chunk of the <c>OnChunk</c> call.</summary>
    /// <remarks>Needs <c>stream.read</c>.</remarks>
    public static Chunk ReadChunk()
    {
        byte[] data = Body.ReadToEnd<ChunkBody>();
        // The end of the chunk, which tells its direction too.
        _ = ReadChunk([], out Direction direction);
        return new Chunk(data, direction);
    }

    private readonly struct ChunkBody : IBody
    {
        public static int Read(long offset, Span<byte> destination) => ReadChunk(destination, out _);
    }

    /// <summary>Replaces the chunk that the gateway forwards.</summary>
    /// <param name="chunk">The new chunk.</param>
    /// <remarks>Needs <c>stream.write</c>.</remarks>
    public static void ReplaceChunk(string chunk)
    {
        Utf8 text = new(chunk, stackalloc byte[Buffers.Argument]);
        ReplaceChunk(text.Bytes);
    }

    /// <inheritdoc cref="ReplaceChunk(string)"/>
    public static void ReplaceChunk(ReadOnlySpan<byte> chunk)
    {
        fixed (byte* p = chunk)
        {
            Call.Check(Imports.chunk_replace(p, chunk.Length), nameof(Imports.chunk_replace));
        }
    }

    /// <summary>
    /// Returns a value of the request's context, <see langword="null"/> when it is
    /// unset.
    /// </summary>
    /// <param name="key">The key of the value.</param>
    /// <remarks>Needs <c>context.use</c>.</remarks>
    public static string? GetContext(string key)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n = ReadContext(key, ref output);
        return n < 0 ? null : output.ToText(n);
    }

    /// <summary>
    /// Returns a value of the request's context as it was set,
    /// <see langword="null"/> when it is unset.
    /// </summary>
    /// <param name="key">The key of the value.</param>
    /// <remarks>Needs <c>context.use</c>.</remarks>
    public static byte[]? GetContextBytes(string key)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n = ReadContext(key, ref output);
        return n < 0 ? null : output.ToArray(n);
    }

    private static int ReadContext(string key, ref Output output)
    {
        Utf8 text = new(key, stackalloc byte[Buffers.Argument]);
        int n;
        do
        {
            fixed (byte* kp = text.Bytes, o = output.Buffer)
            {
                n = Call.CheckPresent(Imports.context_get(kp, text.Length, o, output.Capacity), nameof(Imports.context_get));
            }
        }
        while (output.Grow(n));
        return n;
    }

    /// <summary>
    /// Sets a value of the request's context, which every Phase of the request
    /// reads.
    /// </summary>
    /// <param name="key">The key of the value.</param>
    /// <param name="value">The value.</param>
    /// <remarks>Needs <c>context.use</c>.</remarks>
    public static void SetContext(string key, string value)
    {
        Utf8 text = new(value, stackalloc byte[Buffers.Argument]);
        SetContext(key, text.Bytes);
    }

    /// <inheritdoc cref="SetContext(string, string)"/>
    public static void SetContext(string key, ReadOnlySpan<byte> value)
    {
        Utf8 text = new(key, stackalloc byte[Buffers.Argument]);
        fixed (byte* kp = text.Bytes, vp = value)
        {
            Call.Check(Imports.context_set(kp, text.Length, vp, value.Length), nameof(Imports.context_set));
        }
    }

    /// <summary>
    /// Returns a value of the State Store, the decimal text that an increment left;
    /// <see langword="null"/> when it is unset.
    /// </summary>
    /// <param name="key">The key of the value.</param>
    /// <remarks>Needs <c>state.read</c>.</remarks>
    public static string? GetState(string key)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        Utf8 text = new(key, stackalloc byte[Buffers.Argument]);
        int n;
        do
        {
            fixed (byte* kp = text.Bytes, o = output.Buffer)
            {
                n = Call.CheckPresent(Imports.state_get(kp, text.Length, o, output.Capacity), nameof(Imports.state_get));
            }
        }
        while (output.Grow(n));
        return n < 0 ? null : output.ToText(n);
    }

    /// <summary>
    /// Adds to an integer of the State Store and returns its new value. In
    /// <c>OnLog</c> the write waits for no answer and the result is 0.
    /// </summary>
    /// <param name="key">The key of the integer.</param>
    /// <param name="delta">What to add.</param>
    /// <param name="ttl">When a key without an expiry expires, in whole milliseconds.</param>
    /// <remarks>Needs <c>state.write</c>.</remarks>
    public static long IncrementState(string key, long delta, TimeSpan ttl)
    {
        Utf8 text = new(key, stackalloc byte[Buffers.Argument]);
        long value = 0;
        fixed (byte* kp = text.Bytes)
        {
            Call.Check(Imports.state_incr(kp, text.Length, delta, ttl.Ticks / TimeSpan.TicksPerMillisecond, &value), nameof(Imports.state_incr));
        }
        return value;
    }

    /// <summary>Adds to a guest event counter.</summary>
    /// <param name="name">The name of the counter.</param>
    /// <param name="value">What to add.</param>
    /// <remarks>Needs <c>metrics.write</c>.</remarks>
    public static void AddMetric(string name, long value)
    {
        Utf8 text = new(name, stackalloc byte[Buffers.Argument]);
        fixed (byte* np = text.Bytes)
        {
            Call.Check(Imports.metric_add(np, text.Length, value), nameof(Imports.metric_add));
        }
    }

    /// <summary>Returns the digest of an input.</summary>
    /// <param name="algorithm">The algorithm.</param>
    /// <param name="input">The input.</param>
    /// <remarks>Needs <c>crypto.use</c>.</remarks>
    public static byte[] ComputeDigest(Alg algorithm, ReadOnlySpan<byte> input)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n;
        do
        {
            fixed (byte* ip = input, o = output.Buffer)
            {
                n = Call.Check(Imports.crypto_digest((int)algorithm, ip, input.Length, o, output.Capacity), nameof(Imports.crypto_digest));
            }
        }
        while (output.Grow(n));
        return output.ToArray(n);
    }

    /// <summary>Returns the HMAC of an input.</summary>
    /// <param name="algorithm">The algorithm of the digest.</param>
    /// <param name="key">The key.</param>
    /// <param name="input">The input.</param>
    /// <remarks>Needs <c>crypto.use</c>.</remarks>
    public static byte[] ComputeHmac(Alg algorithm, ReadOnlySpan<byte> key, ReadOnlySpan<byte> input)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n;
        do
        {
            fixed (byte* kp = key, ip = input, o = output.Buffer)
            {
                n = Call.Check(Imports.crypto_hmac((int)algorithm, kp, key.Length, ip, input.Length, o, output.Capacity), nameof(Imports.crypto_hmac));
            }
        }
        while (output.Grow(n));
        return output.ToArray(n);
    }
}
