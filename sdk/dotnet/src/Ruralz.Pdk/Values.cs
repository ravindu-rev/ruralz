// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

namespace Ruralz.Pdk;

/// <summary>One header field: a lowercased name and one value.</summary>
/// <param name="Name">The name, lowercased.</param>
/// <param name="Value">The value; bytes that are not UTF-8 read as U+FFFD.</param>
public readonly record struct Header(string Name, string Value);

/// <summary>One header field with its value as received.</summary>
/// <param name="Name">The name, lowercased.</param>
/// <param name="Value">The bytes of the value.</param>
public readonly record struct HeaderBytes(string Name, byte[] Value);

/// <summary>A chunk of a stream.</summary>
/// <param name="Data">Its bytes, which the Plugin may keep and change.</param>
/// <param name="Direction">The way it goes.</param>
public readonly record struct Chunk(byte[] Data, Direction Direction);
