// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Text;

namespace Ruralz.Pdk;

/// <summary>The sizes of the buffers a call puts on the stack.</summary>
internal static class Buffers
{
    /// <summary>Holds the UTF-8 of an argument; a longer one takes an array.</summary>
    internal const int Argument = 256;

    /// <summary>
    /// The first capacity of an output buffer. The host answers a longer value
    /// with its length and writes nothing, and the call is made again with that
    /// capacity.
    /// </summary>
    internal const int Output = 256;

    /// <summary>The first capacity for a list of headers.</summary>
    internal const int List = 1024;

    /// <summary>The first part of a body or a chunk that is read whole.</summary>
    internal const int Read = 4096;

    /// <summary>Zeroes a buffer that held host data.</summary>
    internal static unsafe void Zero(Span<byte> buffer)
    {
        fixed (byte* p = buffer)
        {
            Native.ruralz_pdk_zero(p, buffer.Length);
        }
    }
}

/// <summary>The UTF-8 of a text argument, a lone surrogate as U+FFFD.</summary>
internal readonly ref struct Utf8
{
    internal readonly ReadOnlySpan<byte> Bytes;

    /// <summary>Encodes <paramref name="text"/>, into <paramref name="stack"/> when it fits.</summary>
    internal Utf8(string text, Span<byte> stack)
    {
        ArgumentNullException.ThrowIfNull(text);
        Bytes = Encoding.UTF8.TryGetBytes(text, stack, out int written) ? stack[..written] : Encoding.UTF8.GetBytes(text);
    }

    internal int Length => Bytes.Length;
}

/// <summary>
/// The output buffer of a Host Function call, which is made again while
/// <see cref="Grow"/> says so. Every buffer the host wrote into is zeroed before
/// it is dropped, unless the caller gets it.
/// </summary>
internal ref struct Output
{
    private byte[]? array;

    /// <summary>Starts with <paramref name="stack"/>.</summary>
    internal Output(Span<byte> stack) => Buffer = stack;

    /// <summary>Where the host writes.</summary>
    internal Span<byte> Buffer { get; private set; }

    internal readonly int Capacity => Buffer.Length;

    /// <summary>
    /// Whether <paramref name="result"/>, what the call returned, is the length
    /// of a value that does not fit: the buffer then has that capacity.
    /// </summary>
    internal bool Grow(int result)
    {
        if (result <= Capacity)
        {
            return false;
        }
        Buffers.Zero(Buffer);
        Buffer = array = new byte[result];
        return true;
    }

    /// <summary>The first <paramref name="length"/> bytes, for the caller to keep.</summary>
    internal readonly byte[] ToArray(int length)
    {
        if (array is not null && array.Length == length)
        {
            return array;
        }
        byte[] value = Buffer[..length].ToArray();
        Buffers.Zero(Buffer);
        return value;
    }

    /// <summary>The first <paramref name="length"/> bytes as text, what is not UTF-8 as U+FFFD.</summary>
    internal readonly string ToText(int length)
    {
        string value = Encoding.UTF8.GetString(Buffer[..length]);
        Buffers.Zero(Buffer);
        return value;
    }
}
