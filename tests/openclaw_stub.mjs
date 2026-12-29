import { register } from "node:module";

const hookSource = `
export async function resolve(specifier, context, nextResolve) {
  if (specifier === "openclaw" || specifier.startsWith("openclaw/")) {
    return {
      shortCircuit: true,
      url: "data:text/javascript," + encodeURIComponent(
        "export class KeyedAsyncQueue { enqueue(_k, fn) { return fn(); } }\\n" +
        "export default {};\\n"
      ),
    };
  }
  return nextResolve(specifier, context);
}
`;

register("data:text/javascript," + encodeURIComponent(hookSource));
