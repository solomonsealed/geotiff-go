// The part of the Worker that can't be Go: it starts the Go module on the first
// request, because Workers forbid the randomness and timers Go's runtime needs at
// startup in global scope.
import "./build/wasm_exec.js";
import goModule from "./build/app.wasm";

let ready;

function startGo() {
  if (!ready) {
    ready = (async () => {
      const go = new Go();
      const instance = await WebAssembly.instantiate(goModule, go.importObject);
      go.run(instance);
      if (typeof globalThis.__goWorkerFetch !== "function") {
        throw new Error("the Go program did not call cfworker.Serve");
      }
    })();
  }
  return ready;
}

export default {
  async fetch(request, env, ctx) {
    await startGo();
    return globalThis.__goWorkerFetch(request, env, ctx);
  },
};
