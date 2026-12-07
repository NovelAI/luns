// colorFor is a pure function: every colour it returns meets the contrast target on the lightest
// panel background, the same text always maps to the same colour, and different texts spread out.
import { expect, test } from "@playwright/test";
import { COLOR_BACKGROUND, MIN_CONTRAST, colorFor, contrast, envCategory, hexToRgb, luminance } from "../src/lib/color";

test("colorFor returns readable, stable, and varied colours", () => {
  const bg = luminance(hexToRgb(COLOR_BACKGROUND));
  const words = ["AWS", "DB", "REDIS", "KAFKA", "OTEL", "NODE", "PYTHON", "JAVA", "CM", "FROM", "POD", "HTTP", "GRPC", "S3", "API", "LOG"];
  const inputs = [...words, ...Array.from({ length: 4000 }, (_, i) => `x${i.toString(36)}`)];
  for (const t of inputs) {
    const c = colorFor(t);
    expect(c, t).toMatch(/^#[0-9a-f]{6}$/);
    expect(contrast(luminance(hexToRgb(c)), bg), `${t} ${c}`).toBeGreaterThanOrEqual(MIN_CONTRAST);
    expect(colorFor(t)).toBe(c);
  }
  expect(new Set(words.map(colorFor)).size, "distinct colours for common prefixes").toBeGreaterThanOrEqual(words.length - 2);
  expect(new Set(inputs.map(colorFor)).size).toBeGreaterThan(300);
  expect([envCategory("AWS_REGION"), envCategory("PATH"), envCategory("_X"), envCategory("A_B_C")]).toEqual(["AWS", null, null, "A"]);
});
