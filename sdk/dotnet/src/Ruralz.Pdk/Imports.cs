// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System.Runtime.InteropServices;

namespace Ruralz.Pdk;

/// <summary>
/// The Host Functions of the <c>ruralz.plugin.v1</c> import module, by their
/// names there (docs/architecture/05-wasm-plugin-system.md "Host Function
/// table"). The compiler imports those that the code of a Plugin reaches and no
/// other, so the Capabilities the host derives from the imports are the ones its
/// code uses.
/// </summary>
internal static unsafe class Imports
{
    private const string Module = "ruralz.plugin.v1";

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int log(int level, byte* p, int l);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int clock_now(long* at);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int random_bytes(byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int request_info(int field, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int request_header_get(byte* np, int nl, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int request_headers_list(byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int request_header_set(byte* np, int nl, byte* vp, int vl);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int request_header_remove(byte* np, int nl);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int request_body_read(long offset, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int request_body_replace(byte* p, int l);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int consumer_info(int field, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int response_header_get(byte* np, int nl, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int response_header_set(byte* np, int nl, byte* vp, int vl);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int response_body_read(long offset, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int response_body_replace(byte* p, int l);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int response_send(int status, byte* p, int l);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int chunk_read(byte* o, int c, int* direction);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int chunk_replace(byte* p, int l);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int context_get(byte* kp, int kl, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int context_set(byte* kp, int kl, byte* vp, int vl);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int state_get(byte* kp, int kl, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int state_incr(byte* kp, int kl, long delta, long ttlMillis, long* value);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int metric_add(byte* np, int nl, long value);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int crypto_digest(int alg, byte* ip, int il, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int crypto_hmac(int alg, byte* kp, int kl, byte* ip, int il, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int crypto_key_sign(int key, byte* ip, int il, byte* o, int c);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int crypto_key_verify(int key, byte* ip, int il, byte* sp, int sl);

    [WasmImportLinkage, DllImport(Module)]
    internal static extern int crypto_key_hmac(int key, byte* ip, int il, byte* o, int c);
}

/// <summary>The functions of the package's own native source, build/pdk.c.</summary>
internal static unsafe class Native
{
    private const string Library = "ruralz_pdk";

    /// <summary>Writes <paramref name="l"/> bytes as one error line of the guest log.</summary>
    [DllImport(Library)]
    internal static extern void ruralz_pdk_report(byte* p, int l);

    /// <summary>Zeroes <paramref name="l"/> bytes, which no optimization leaves out.</summary>
    [DllImport(Library)]
    internal static extern void ruralz_pdk_zero(byte* p, nint l);

    /// <summary>
    /// Tells whether the random bytes that the runtime asks for are its own seeds,
    /// for which they need not be random.
    /// </summary>
    [DllImport(Library)]
    internal static extern void ruralz_pdk_seeding(int on);

    /// <summary>Traps.</summary>
    [DllImport(Library)]
    internal static extern void ruralz_pdk_trap();

    /// <summary>Traps as an instance that reached its memory limit does.</summary>
    [DllImport(Library)]
    internal static extern void ruralz_pdk_out_of_memory();
}
