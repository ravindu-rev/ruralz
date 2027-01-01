// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

namespace Ruralz.Pdk;

/// <summary>What the Host Functions returned in the call under way.</summary>
internal static class Call
{
    /// <summary>
    /// The first Host Function that ended the call with a sticky error, which the
    /// host fails even when the Plugin catches it.
    /// </summary>
    private static HostException? ended;

    /// <summary>Starts a call.</summary>
    internal static void Begin() => ended = null;

    /// <summary>Returns the sticky error that ended the call, if one did.</summary>
    internal static HostException? Ended => ended;

    /// <summary>Returns the result of a Host Function that is no error, and throws one that is.</summary>
    internal static int Check(int result, string hostFunction)
    {
        if (result >= 0)
        {
            return result;
        }
        HostException error = new(hostFunction, (Err)result);
        if (error.IsSticky)
        {
            ended ??= error;
        }
        throw error;
    }

    /// <summary>
    /// Returns the result of a Host Function whose value may be absent, negative
    /// for one that is, and throws every other error.
    /// </summary>
    internal static int CheckPresent(int result, string hostFunction) =>
        result == (int)Err.Absent ? result : Check(result, hostFunction);
}
