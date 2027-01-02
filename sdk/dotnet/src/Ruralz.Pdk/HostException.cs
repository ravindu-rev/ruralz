// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;

namespace Ruralz.Pdk;

/// <summary>
/// The error a Host Function returned. One that a Phase method does not catch
/// makes the Phase return <see cref="PhaseResult.CannotDecide"/>, and the
/// instance lives on.
/// </summary>
public sealed class HostException : Exception
{
    internal HostException(string hostFunction, Err code)
        : base(hostFunction + ": " + Describe(code))
    {
        HostFunction = hostFunction;
        Code = code;
    }

    /// <summary>The ABI's error.</summary>
    public Err Code { get; }

    /// <summary>The Host Function, by its name in the ABI.</summary>
    public string HostFunction { get; }

    /// <summary>
    /// Whether the error ends the Phase call: after <see cref="Err.Phase"/>,
    /// <see cref="Err.Budget"/> or <see cref="Err.Denied"/> the host fails it
    /// whatever the Plugin returns.
    /// </summary>
    public bool IsSticky => Sticky(Code);

    internal static bool Sticky(Err code) => code is Err.Phase or Err.Budget or Err.Denied;

    private static string Describe(Err code) => code switch
    {
        Err.Absent => "absent",
        Err.Phase => "not valid in this Phase",
        Err.Budget => "budget exhausted",
        Err.Limit => "limit reached",
        Err.Unavailable => "unavailable",
        Err.Invalid => "invalid argument",
        Err.Denied => "Capability not granted",
        _ => "unknown error",
    };
}
