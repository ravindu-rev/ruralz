// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Buffers.Binary;
using System.Text;

namespace Ruralz.Pdk;

/// <summary>
/// Reads the header list encoding of the ABI: per field a little-endian 32-bit
/// length and the name, then a length and the value.
/// </summary>
internal ref struct HeaderList
{
    private ReadOnlySpan<byte> rest;

    internal HeaderList(ReadOnlySpan<byte> list) => rest = list;

    /// <summary>Returns how many fields the list holds.</summary>
    internal readonly int Count()
    {
        HeaderList list = this;
        int count = 0;
        for (; !list.rest.IsEmpty; count++)
        {
            _ = list.Read();
            _ = list.Read();
        }
        return count;
    }

    /// <summary>Returns the next name or value.</summary>
    internal ReadOnlySpan<byte> Read()
    {
        if (rest.Length < sizeof(uint))
        {
            throw Malformed();
        }
        uint length = BinaryPrimitives.ReadUInt32LittleEndian(rest);
        rest = rest[sizeof(uint)..];
        if (length > (uint)rest.Length)
        {
            throw Malformed();
        }
        ReadOnlySpan<byte> field = rest[..(int)length];
        rest = rest[(int)length..];
        return field;
    }

    /// <summary>Returns the next name or value as text.</summary>
    internal string ReadText() => Encoding.UTF8.GetString(Read());

    private static InvalidOperationException Malformed() => new("the host returned a malformed header list");
}
