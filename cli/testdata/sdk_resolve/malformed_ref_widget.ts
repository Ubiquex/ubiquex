import { intent, resource, stack } from "@ubx/sdk";
import { FakeWidget } from "./bindings.ts";

// The type checker can't see what is wrong with the tag, and ubx has to refuse it.
export default stack("payments", () => {
  intent({ summary: "add widget1 with a tag that has another one's id" });
  resource(FakeWidget, "main", { name: "main" });
  const tags = { vpc: { $ref: "payments.fake_widget.main.id" } } as unknown as Record<string, string>;
  resource(FakeWidget, "widget1", { name: "widget1", tags });
});
