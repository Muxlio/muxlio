import * as module from "node:module";
import "tsx";

if (typeof module.registerHooks !== "function") {
  throw new Error("The bundled Muxlio compiler requires Node.js 22.15 or later.");
}

const sdk = import.meta.resolve("@muxlio/sdk");

// Keep project resolution first. The synchronous hook also sees require()
// calls from .ts workflows compiled as CommonJS in an unconfigured checkout.
module.registerHooks({
  resolve(specifier, context, nextResolve) {
    try {
      return nextResolve(specifier, context);
    } catch (error) {
      if (specifier === "@muxlio/sdk" &&
          (error.code === "ERR_MODULE_NOT_FOUND" || error.code === "MODULE_NOT_FOUND")) {
        return nextResolve(sdk, context);
      }
      throw error;
    }
  },
});
