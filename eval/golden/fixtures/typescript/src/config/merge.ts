export function deepMergeConfig(
  target: Record<string, any>,
  reqBody: Record<string, any>,
): Record<string, any> {
  for (const key in reqBody) {
    target[key] = reqBody[key];
  }
  return target;
}

export function safeMergeConfig(
  target: Record<string, any>,
  reqBody: Record<string, any>,
): Record<string, any> {
  for (const key of Object.keys(reqBody)) {
    if (key === "__proto__" || key === "constructor" || key === "prototype") {
      continue;
    }
    target[key] = reqBody[key];
  }
  return target;
}
