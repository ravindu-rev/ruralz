// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Runs once, before the script of the Plugin, and returns the class of the
// errors the Host Functions throw. deniedClock and deniedRandom are the Host
// Functions clock_now and random_bytes when the Plugin does not hold their
// Capability, and undefined when it does: a call of either then throws what
// a call of any other undeclared Host Function throws, and so does the part
// of the language that would need it.
(function (deniedClock, deniedRandom) {
  "use strict";

  if (deniedClock !== undefined) {
    const Native = Date;
    const now = () => deniedClock();
    const Denied = new Proxy(Native, {
      apply: now,
      construct: (target, args, newTarget) =>
        args.length === 0 ? now() : Reflect.construct(target, args, newTarget),
    });
    Native.now = now;
    Native.prototype.constructor = Denied;
    globalThis.Date = Denied;
  }

  if (deniedRandom !== undefined) {
    Math.random = () => deniedRandom(8);
  }

  class HostError extends Error {
    constructor(code, hostFunction, reason) {
      super(`${hostFunction}: ${reason}`);
      Error.captureStackTrace(this, HostError);
      this.code = code;
      this.hostFunction = hostFunction;
    }
  }
  Object.defineProperty(HostError.prototype, "name", {
    value: "HostError",
    writable: true,
    configurable: true,
  });
  return HostError;
});
