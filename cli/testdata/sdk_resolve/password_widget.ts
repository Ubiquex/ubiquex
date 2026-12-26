import { intent, resource, stack } from "@ubx/sdk";
import { FakeWidget } from "./bindings.ts";

// The value is made up, and ubx has to refuse it.
export default stack("payments", () => {
  intent({ summary: "add widget1 with a typed password" });
  resource(FakeWidget, "widget1", { name: "widget1", password: "Typed-made-up-1" });
});
