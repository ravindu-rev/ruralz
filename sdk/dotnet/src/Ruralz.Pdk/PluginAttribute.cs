// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

using System;

namespace Ruralz.Pdk;

/// <summary>
/// Marks the class that is the Plugin: a static class with one method per Phase
/// it implements, each named as the Phase, and a method <c>Configure</c> when it
/// takes a config.
/// </summary>
/// <remarks>
/// <para>
/// A Phase method is static, takes nothing and returns a
/// <see cref="PhaseResult"/>. <c>Configure</c> is static, takes the Policy's
/// config as a <see cref="System.Text.Json.JsonElement"/>, or as its JSON text in
/// a <c>ReadOnlySpan&lt;byte&gt;</c>, and returns nothing or whether it accepts
/// the config. The package generates the exports of Plugin ABI v1 from them.
/// </para>
/// <para>
/// Static fields last as long as the instance, which serves many requests one
/// after another; their initializers run before <c>Configure</c>, when the host
/// activates the Plugin.
/// </para>
/// </remarks>
[AttributeUsage(AttributeTargets.Class, Inherited = false)]
public sealed class PluginAttribute : Attribute;
