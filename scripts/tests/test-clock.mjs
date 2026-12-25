// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// test-clock.mjs — imported by the plugin tests, as test-clock.sh is sourced by
// the hook tests. How long a hook takes depends on the load of the host; what it
// starts, and how long it is willing to wait, do not. This file measures those:
//
//   children          every child process started since the import, in order:
//                     {file, args, options, child, ended}
//   onClock(run)      runs an async function on a clock of the test's own and
//                     returns {value, waited, stuck}: `waited` is the time (ms)
//                     its timers asked for, to the millisecond
//   until(cond)       waits for something another process does; false after 60 s,
//                     which only a broken test reaches
//   tick()            lets everything that is ready run
//
// On the clock, setTimeout and Date.now are replaced. Time stands still while the
// function works and while a child process runs; when nothing else is left to do
// it jumps to the next timer. {hung: true} says that a running child will not end:
// time goes on without it, and the caller kills it.

import childProcess from "node:child_process";
import { syncBuiltinESMExports } from "node:module";

const real = { setTimeout: globalThis.setTimeout, clearTimeout: globalThis.clearTimeout, now: Date.now };
const pause = (ms) => new Promise((resolve) => { real.setTimeout(resolve, ms); });
export const tick = async () => { for (let i = 0; i < 10; i++) await new Promise((resolve) => setImmediate(resolve)); };

export const children = [];
let onTheClock = false;
for (const name of ["spawn", "execFile"]) {
  const start = childProcess[name];
  childProcess[name] = (file, args, options, ...rest) => {
    const entry = { file, args, options, ended: false };
    // execFile's own limit runs on the host's time: on the clock it is recorded, not armed.
    const given = onTheClock && options?.timeout ? { ...options, timeout: 0 } : options;
    entry.child = start(file, args, given, ...rest);
    for (const event of ["close", "error"]) entry.child.on(event, () => { entry.ended = true; });
    children.push(entry);
    return entry.child;
  };
}
syncBuiltinESMExports();

export async function until(cond) {
  for (const end = real.now() + 60_000; real.now() < end; await pause(10)) if (cond()) return true;
  return cond();
}

export async function onClock(run, { hung = false } = {}) {
  const first = children.length, start = real.now(), timers = new Set();
  let now = start, done = false, result;
  onTheClock = true;
  Date.now = () => now;
  globalThis.setTimeout = (fn, ms = 0, ...args) => {
    const timer = { at: now + Math.max(1, Number(ms) || 0), fn: () => fn(...args), ref: () => timer, unref: () => timer };
    timers.add(timer);
    return timer;
  };
  globalThis.clearTimeout = (timer) => { if (!timers.delete(timer)) real.clearTimeout(timer); };
  try {
    const running = run().then((value) => { result = { value }; }, (error) => { result = { error }; }).then(() => { done = true; });
    for (;;) {
      await tick();
      if (done) break;
      if (!hung && children.slice(first).some((c) => !c.ended)) { await pause(5); continue; }
      const next = [...timers].sort((a, b) => a.at - b.at)[0];
      if (!next) return { waited: now - start, stuck: true };
      timers.delete(next);
      now = Math.max(now, next.at);
      next.fn();
    }
    await running;
  } finally {
    onTheClock = false;
    Date.now = real.now;
    globalThis.setTimeout = real.setTimeout;
    globalThis.clearTimeout = real.clearTimeout;
  }
  if (result.error) throw result.error;
  return { value: result.value, waited: now - start, stuck: false };
}
