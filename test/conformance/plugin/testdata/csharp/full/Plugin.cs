// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Linq;
using System.Text;
using System.Text.Json;
using Ruralz.Pdk;

/// <summary>
/// The C# PDK's conformance guest: every Host Function through the PDK, in every
/// Phase, the case a request's <c>x-case</c> header names. It reports what it
/// reads as log lines <c>key=value</c>, which the suite compares
/// (test/conformance/plugin).
/// </summary>
[Plugin]
static class FullGuest
{
    /// <summary>The config as the host gave it.</summary>
    static string text = "";

    /// <summary>The value of the config's secret.</summary>
    static string token = "";

    static Key signer;
    static Key es;

    /// <summary>Holds an array, which the compiler would leave out were it never used.</summary>
    static byte[] kept = [];

    internal static void Configure(JsonElement config)
    {
        text = config.GetRawText();
        token = config.GetProperty("token").GetString()!;
        signer = new Key(config.GetProperty("signer").GetInt32());
        es = new Key(config.GetProperty("es").GetInt32());
    }

    internal static PhaseResult OnRequestHeaders()
    {
        switch (Host.GetRequestHeader("x-case"))
        {
            case "info":
                foreach (RequestInfoField field in Enum.GetValues<RequestInfoField>())
                {
                    Attempt($"info.{(int)field}", () => Host.GetRequestInfo(field));
                }
                break;
            case "headers":
                Attempt("get", () => Host.GetRequestHeader("x-one"));
                Attempt("authlen", () => Host.GetRequestHeader("authorization")?.Length);
                Attempt("missing", () => Host.GetRequestHeader("x-missing"));
                Attempt("list", () => string.Join(',', Host.GetRequestHeaders().Select(h => $"{h.Name}:{h.Value}")));
                Attempt("set", () => Host.SetRequestHeader("x-set", "yes"));
                Attempt("longvalue", () => Host.SetRequestHeader("x-set", new string('v', 8 * 1024 + 1)));
                Attempt("remove", () => Host.RemoveRequestHeader("x-gone"));
                Attempt("badname", () => Host.SetRequestHeader("bad name", "v"));
                break;
            case "consumer":
                foreach (ConsumerInfoField field in Enum.GetValues<ConsumerInfoField>())
                {
                    Attempt($"consumer.{(int)field}", () => Host.GetConsumerInfo(field));
                }
                break;
            case "respond":
                Host.SendResponse(451, "blocked");
                return PhaseResult.Respond;
            case "context":
                Attempt("set", () => Host.SetContext("k", "v1"));
                break;
            case "context-fresh":
                Attempt("ctx", () => Host.GetContext("k"));
                break;
            case "state":
                Attempt("incr", () => Host.IncrementState("hits", 2, TimeSpan.FromMinutes(1)));
                break;
            case "state-get":
                Attempt("get", () => Host.GetState("hits"));
                break;
            case "state-budget":
                Host.IncrementState("hits", 1, TimeSpan.FromMinutes(1));
                Attempt("second", () => Host.GetState("hits"));
                break;
            case "metric":
                Attempt("ok", () => Host.AddMetric("hits", 1));
                Attempt("bad", () => Host.AddMetric("Bad Name", 1));
                Attempt("negative", () => Host.AddMetric("hits", -1));
                break;
            case "crypto":
                Crypto();
                break;
            case "clock":
                Attempt("now", () => Host.GetUnixTimeNanoseconds());
                Attempt("random", () => Convert.ToHexStringLower(Host.GetRandomBytes(4)));
                break;
            case "log":
                Host.Log(Level.Debug, "level-debug");
                Host.Log(Level.Warn, "level-warn");
                Host.Log(Level.Error, "level-error");
                break;
            case "secret":
                Report("token", token);
                break;
            case "trap":
                throw new InvalidOperationException("conformance trap");
            case "deadline":
                Forever();
                break;
            case "parked":
                Attempt("get", () => Host.GetState("parked"));
                Forever();
                break;
            case "memory":
                kept = new byte[64 << 20];
                Report("len", kept.Length);
                break;
            case "advisory":
                Attempt("missing", () => Host.GetRequestHeader("x-missing"));
                break;
        }
        return PhaseResult.Continue;
    }

    internal static PhaseResult OnRequestBody()
    {
        if (Host.GetRequestHeader("x-case") == "body")
        {
            byte[] body = Host.GetRequestBody();
            Report("len", body.Length);
            Attempt("replace", () => Host.ReplaceRequestBody(Upper(body)));
        }
        return PhaseResult.Continue;
    }

    internal static PhaseResult OnRoute() => PhaseResult.Continue;

    internal static PhaseResult OnUpstreamRequest()
    {
        if (Host.GetRequestHeader("x-case") == "upstream")
        {
            Attempt("set", () => Host.SetRequestHeader("x-leg", "1"));
        }
        return PhaseResult.Continue;
    }

    internal static PhaseResult OnUpstreamResponseHeaders()
    {
        if (Host.GetRequestHeader("x-case") == "response")
        {
            Attempt("up", () => Host.GetResponseHeader("x-up"));
            Attempt("set", () => Host.SetResponseHeader("x-seen", "1"));
        }
        return PhaseResult.Continue;
    }

    internal static PhaseResult OnUpstreamResponseBody()
    {
        if (Host.GetRequestHeader("x-case") == "response")
        {
            byte[] body = Host.GetResponseBody();
            Report("body", Encoding.UTF8.GetString(body));
            Attempt("replace", () => Host.ReplaceResponseBody(Upper(body)));
        }
        return PhaseResult.Continue;
    }

    internal static PhaseResult OnResponse()
    {
        switch (Host.GetRequestHeader("x-case"))
        {
            case "response":
                Attempt("final", () => Host.SetResponseHeader("x-final", "1"));
                break;
            case "context":
                Attempt("ctx", () => Host.GetContext("k"));
                break;
            case "sticky":
                // request_header_set is not valid in onResponse: ERR_PHASE is
                // sticky, so the call fails whatever the guest returns.
                try
                {
                    Host.SetRequestHeader("x", "y");
                }
                catch (HostException)
                {
                    return PhaseResult.Continue;
                }
                break;
        }
        return PhaseResult.Continue;
    }

    internal static PhaseResult OnLog() => PhaseResult.Continue;

    internal static PhaseResult OnChunk()
    {
        Chunk chunk = Host.ReadChunk();
        string data = Encoding.UTF8.GetString(chunk.Data);
        Report("chunk", data);
        Report("dir", (int)chunk.Direction);
        Attempt("replace", () => Host.ReplaceChunk(Upper(chunk.Data)));
        return data == "end" ? PhaseResult.EndStream : PhaseResult.Continue;
    }

    static void Crypto()
    {
        Attempt("digest", () => Convert.ToHexStringLower(Host.ComputeDigest(Alg.Sha256, "abc"u8)));
        Attempt("hmac", () => Convert.ToHexStringLower(Host.ComputeHmac(Alg.Sha256, "key"u8, "abc"u8)));
        Attempt("keyhmac", () => Convert.ToHexStringLower(signer.ComputeHmac("abc"u8)));
        byte[] signature = es.Sign("abc"u8);
        Report("signlen", signature.Length);
        // A signature that does not match is ERR_INVALID in the ABI.
        Report("verify", es.Verify("abc"u8, signature) ? "ok" : "!invalid");
        Report("verifybad", es.Verify("abd"u8, signature) ? "ok" : "!invalid");
        Attempt("unknownkey", () => new Key(99).ComputeHmac("abc"u8));
        Report("handles", $"{signer.Handle},{es.Handle}");
        Report("keyless", text.Contains("PRIVATE KEY") || text.Contains("hmac-secret") ? "false" : "true");
    }

    static void Forever()
    {
        while (true)
        {
        }
    }

    static string Upper(byte[] data) => Encoding.UTF8.GetString(data).ToUpperInvariant();

    static void Report(string key, object? value) => Host.Log(Level.Info, $"{key}={value}");

    /// <summary>Reports the value that a call returns, or why it has none.</summary>
    static void Attempt(string key, Func<object?> read)
    {
        try
        {
            // The PDK throws no error for a value that is absent.
            Report(key, read() ?? Name(Err.Absent));
        }
        catch (HostException error)
        {
            Report(key, Name(error.Code));
        }
    }

    /// <summary>Reports that a call which returns nothing succeeded, or why it failed.</summary>
    static void Attempt(string key, Action change) => Attempt(key, () =>
    {
        change();
        return "";
    });

    /// <summary>The name that the suite gives an error of the ABI.</summary>
    static string Name(Err code) => "!" + code.ToString().ToLowerInvariant();
}
