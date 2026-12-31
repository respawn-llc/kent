import { expect, test } from "bun:test";
import { render, screen } from "@testing-library/react";
import { ReducedMotionContext, Shimmer } from "@/ui";

test("a shimmer keeps the loading image mounted and releases the placeholder when motion is disabled", () => {
  const preview = (loading: boolean, reduced: boolean) => (
    <ReducedMotionContext.Provider value={reduced}>
      <Shimmer loading={loading} text="preview">
        <img alt="preview" />
      </Shimmer>
    </ReducedMotionContext.Provider>
  );
  const view = render(preview(true, false));
  const image = screen.getByRole("img", { hidden: true });
  expect(screen.getByText("preview")).toBeInTheDocument();
  view.rerender(preview(false, false));
  expect(screen.getByRole("img")).toBe(image);
  view.rerender(preview(false, true));
  expect(screen.getByRole("img")).toBe(image);
  expect(screen.queryByText("preview")).toBeNull();
});
