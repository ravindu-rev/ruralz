// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;
using System.Globalization;
using System.Linq;
using System.Text;
using System.Text.Json;
using Ruralz.Pdk;

/// <summary>
/// The C# PDK's guest that does one thing in a call, in whichever Phase: the one
/// that a request's <c>x-case</c> header names. That is a Host Function, by its
/// name in the ABI, or a way to pass text and bytes. What the call returns is a
/// log line <c>name=value</c>; an error of the host is left to the PDK
/// (test/conformance/plugin).
/// </summary>
[Plugin]
static class FunctionsGuest
{
    static Key signer;
    static Key es;

    internal static void Configure(JsonElement config)
    {
        signer = new Key(config.GetProperty("signer").GetInt32());
        es = new Key(config.GetProperty("es").GetInt32());
        foreach (JsonElement name in config.GetProperty("calls").EnumerateArray())
        {
            Do(name.GetString()!);
        }
    }

    internal static PhaseResult OnRequestHeaders() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnRequestBody() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnRoute() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnUpstreamRequest() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnUpstreamResponseHeaders() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnUpstreamResponseBody() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnResponse() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnLog() => Do(Host.GetRequestHeader("x-case"));

    internal static PhaseResult OnChunk() => Do(Host.GetRequestHeader("x-case"));

    static PhaseResult Do(string? name)
    {
        string? value = "";
        switch (name)
        {
            case "log":
                Host.Log(Level.Warn, "a line of text");
                Host.Log(Level.Error, "a line of bytes"u8);
                break;
            case "clock_now":
                value = Host.GetUnixTimeNanoseconds().ToString(CultureInfo.InvariantCulture);
                break;
            case "random_bytes":
                value = Convert.ToHexStringLower(Host.GetRandomBytes(4));
                break;
            case "request_info":
                value = Host.GetRequestInfo(RequestInfoField.Method);
                break;
            case "request_header_get":
                value = Host.GetRequestHeader("x-one");
                break;
            case "request_headers_list":
                value = string.Join(',', Host.GetRequestHeaders().Select(h => h.Name));
                break;
            case "request_header_set":
                Host.SetRequestHeader("x-set", "yes");
                break;
            case "request_header_remove":
                Host.RemoveRequestHeader("x-one");
                break;
            case "request_body_read":
                byte[] part = new byte[3];
                value = Encoding.UTF8.GetString(part, 0, Host.ReadRequestBody(1, part));
                break;
            case "request_body_replace":
                Host.ReplaceRequestBody("replaced");
                break;
            case "consumer_info":
                value = Host.GetConsumerInfo(ConsumerInfoField.Name);
                break;
            case "response_header_get":
                value = Host.GetResponseHeader("x-up");
                break;
            case "response_header_set":
                Host.SetResponseHeader("x-set", "yes");
                break;
            case "response_body_read":
                byte[] rest = new byte[8];
                value = Encoding.UTF8.GetString(rest, 0, Host.ReadResponseBody(1, rest));
                break;
            case "response_body_replace":
                Host.ReplaceResponseBody("replaced");
                break;
            case "response_send":
                Host.SendResponse(451, "blocked");
                return PhaseResult.Respond;
            case "chunk_read":
                value = Encoding.UTF8.GetString(Host.ReadChunk().Data);
                break;
            case "chunk_replace":
                Host.ReplaceChunk("replaced");
                break;
            case "context_get":
                value = Host.GetContext("k");
                break;
            case "context_set":
                Host.SetContext("k", "v");
                break;
            case "state_get":
                value = Host.GetState("count");
                break;
            case "state_incr":
                value = Host.IncrementState("count", 3, TimeSpan.FromSeconds(1)).ToString(CultureInfo.InvariantCulture);
                break;
            case "metric_add":
                Host.AddMetric("calls", 1);
                break;
            case "crypto_digest":
                value = Convert.ToHexStringLower(Host.ComputeDigest(Alg.Sha512, "abc"u8));
                break;
            case "crypto_hmac":
                value = Convert.ToHexStringLower(Host.ComputeHmac(Alg.Sha384, "key"u8, "abc"u8));
                break;
            case "crypto_key_sign":
                value = es.Sign("abc"u8).Length.ToString(CultureInfo.InvariantCulture);
                break;
            case "crypto_key_verify":
                value = es.Verify("abc"u8, new byte[64]).ToString();
                break;
            case "crypto_key_hmac":
                value = Convert.ToHexStringLower(signer.ComputeHmac("abc"u8));
                break;

            // The key is declared for another operation.
            case "denied":
                _ = signer.Sign("abc"u8);
                break;
            case "denied and caught":
                try
                {
                    _ = signer.Sign("abc"u8);
                }
                catch (HostException error)
                {
                    value = $"{error.HostFunction} {error.Code} {error.IsSticky}";
                }
                break;

            case "reversed":
                byte[] body = Host.GetRequestBody();
                Array.Reverse(body);
                Host.ReplaceRequestBody(body);
                break;
            case "upper case":
                string text = Encoding.UTF8.GetString(Host.GetRequestBody());
                Host.ReplaceRequestBody(text.ToUpperInvariant());
                value = text.EnumerateRunes().Count().ToString(CultureInfo.InvariantCulture);
                break;
            case "lone surrogate":
                Host.ReplaceRequestBody("a\ud800b");
                break;
            case "header values":
                Host.SetRequestHeader("x-copy", Host.GetRequestHeaderBytes("x-latin"));
                Host.SetRequestHeader("x-euro", "€");
                value = $"{Host.GetRequestHeader("x-text")} {Host.GetRequestHeader("x-latin")}";
                break;
            case "inverted":
                byte[] response = Host.GetResponseBody();
                for (int i = 0; i < response.Length; i++)
                {
                    response[i] ^= 0xff;
                }
                Host.ReplaceResponseBody(response);
                break;
            case "extended":
                Chunk chunk = Host.ReadChunk();
                Host.ReplaceChunk([.. chunk.Data, 0, 255]);
                value = chunk.Direction.ToString();
                break;
        }
        Host.Log(Level.Info, $"{name}={value ?? "null"}");
        return PhaseResult.Continue;
    }
}
