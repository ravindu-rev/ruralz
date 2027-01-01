// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

namespace Ruralz.Pdk;

/// <summary>What the method of a Phase returns.</summary>
public enum PhaseResult
{
    /// <summary>Applies the Policy's <c>failureMode</c>.</summary>
    CannotDecide = -1,

    /// <summary>Passes the request on.</summary>
    Continue = 0,

    /// <summary>
    /// Answers with the response that an accepted <see cref="Host.SendResponse(int, string)"/>
    /// set.
    /// </summary>
    Respond = 1,

    /// <summary>Ends the stream after this chunk, in <c>OnChunk</c>.</summary>
    EndStream = 2,
}
