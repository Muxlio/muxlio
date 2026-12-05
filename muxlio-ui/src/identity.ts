// 12 bytes encode to 16 URL-safe Base64 characters with no padding.
function newID(): string {
  const bytes = new Uint8Array(12);
  while (true) {
    crypto.getRandomValues(bytes);
    const id = btoa(String.fromCharCode(...bytes))
      .replaceAll("+", "-")
      .replaceAll("/", "_");
    if (!id.startsWith("-")) return id;
  }
}
