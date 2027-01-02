// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;

namespace Ruralz.Pdk;

/// <summary>
/// A host-held key, by the handle that <c>Configure</c> received in place of an
/// <c>x-ruralz-key</c> field: the Plugin signs, verifies and computes HMACs with
/// it while its bytes stay in the host.
/// </summary>
/// <param name="handle">The handle.</param>
public readonly unsafe struct Key(int handle) : IEquatable<Key>
{
    /// <summary>The handle.</summary>
    public int Handle { get; } = handle;

    /// <summary>Returns the JWS-form signature of an input by the key.</summary>
    /// <param name="input">The input.</param>
    /// <remarks>Needs <c>crypto.use</c>.</remarks>
    public byte[] Sign(ReadOnlySpan<byte> input)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n;
        do
        {
            fixed (byte* ip = input, o = output.Buffer)
            {
                n = Call.Check(Imports.crypto_key_sign(Handle, ip, input.Length, o, output.Capacity), nameof(Imports.crypto_key_sign));
            }
        }
        while (output.Grow(n));
        return output.ToArray(n);
    }

    /// <summary>Reports whether a signature is the key's JWS-form signature of an input.</summary>
    /// <param name="input">The input.</param>
    /// <param name="signature">The signature.</param>
    /// <remarks>Needs <c>crypto.use</c>.</remarks>
    public bool Verify(ReadOnlySpan<byte> input, ReadOnlySpan<byte> signature)
    {
        fixed (byte* ip = input, sp = signature)
        {
            int result = Imports.crypto_key_verify(Handle, ip, input.Length, sp, signature.Length);
            if (result == (int)Err.Invalid)
            {
                return false;
            }
            Call.Check(result, nameof(Imports.crypto_key_verify));
            return true;
        }
    }

    /// <summary>Returns the HMAC of an input under the key.</summary>
    /// <param name="input">The input.</param>
    /// <remarks>Needs <c>crypto.use</c>.</remarks>
    public byte[] ComputeHmac(ReadOnlySpan<byte> input)
    {
        Output output = new(stackalloc byte[Buffers.Output]);
        int n;
        do
        {
            fixed (byte* ip = input, o = output.Buffer)
            {
                n = Call.Check(Imports.crypto_key_hmac(Handle, ip, input.Length, o, output.Capacity), nameof(Imports.crypto_key_hmac));
            }
        }
        while (output.Grow(n));
        return output.ToArray(n);
    }

    /// <inheritdoc/>
    public bool Equals(Key other) => Handle == other.Handle;

    /// <inheritdoc/>
    public override bool Equals(object? obj) => obj is Key other && Equals(other);

    /// <inheritdoc/>
    public override int GetHashCode() => Handle;

    /// <summary>Whether both are the same key.</summary>
    /// <param name="left">One key.</param>
    /// <param name="right">The other.</param>
    public static bool operator ==(Key left, Key right) => left.Equals(right);

    /// <summary>Whether both are different keys.</summary>
    /// <param name="left">One key.</param>
    /// <param name="right">The other.</param>
    public static bool operator !=(Key left, Key right) => !left.Equals(right);
}
