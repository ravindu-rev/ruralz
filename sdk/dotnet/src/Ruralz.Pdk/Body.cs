// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Collections.Generic;

namespace Ruralz.Pdk;

/// <summary>What the host lets a Plugin read in parts: a body or a chunk.</summary>
internal interface IBody
{
    /// <summary>
    /// Reads into <paramref name="destination"/> and returns the bytes read, 0 at
    /// the end; an error of the host throws.
    /// </summary>
    static abstract int Read(long offset, Span<byte> destination);
}

/// <summary>Reads bodies whole.</summary>
internal static class Body
{
    /// <summary>
    /// The largest part of a body in one array. The collector keeps larger ones
    /// apart, in the segment where the whole body goes.
    /// </summary>
    internal const int LargestPart = 64 << 10;

    /// <summary>
    /// Returns the whole body: its parts, each twice as long as the one before,
    /// then put together in one array. Every part is zeroed before it is dropped.
    /// </summary>
    internal static byte[] ReadToEnd<T>()
        where T : struct, IBody
    {
        List<byte[]> full = [];
        byte[] part = new byte[Buffers.Read];
        int filled = 0;
        int length = 0;
        try
        {
            for (; ; )
            {
                if (filled == part.Length)
                {
                    full.Add(part);
                    part = new byte[Math.Min(2 * part.Length, LargestPart)];
                    filled = 0;
                }
                int n = T.Read(length, part.AsSpan(filled));
                if (n == 0)
                {
                    break;
                }
                filled += n;
                length += n;
            }
            byte[] whole = new byte[length];
            int at = 0;
            foreach (byte[] p in full)
            {
                p.CopyTo(whole, at);
                at += p.Length;
            }
            part.AsSpan(0, filled).CopyTo(whole.AsSpan(at));
            return whole;
        }
        finally
        {
            foreach (byte[] p in full)
            {
                Buffers.Zero(p);
            }
            Buffers.Zero(part);
        }
    }
}
