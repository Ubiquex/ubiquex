import { intent, resource, stack } from "@ubx/sdk";
import { FakeWidget } from "./bindings.ts";

export default stack("payments", () => {
  intent({ summary: "add widget1 with a declared password" });
  resource(FakeWidget, "widget1", { name: "widget1", password: { $secret: { name: "db_password" } } });
});
