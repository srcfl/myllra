import assert from "node:assert/strict";
import { test } from "node:test";
import { redirectFor } from "./route.ts";

const to = (u: string) => redirectFor(new URL(u));

test("www keeps the path and query", () => {
	assert.equal(to("https://www.myllra.io/a/b?x=1"), "https://myllra.io/a/b?x=1");
});

test("other reserved names go to the apex root", () => {
	for (const name of ["app", "api", "mcp", "docs", "status", "admin", "team"]) {
		assert.equal(to(`https://${name}.myllra.io/foo?x=1`), "https://myllra.io/");
	}
});

test("plain http on the apex moves to https", () => {
	assert.equal(to("http://myllra.io/install.sh"), "https://myllra.io/install.sh");
});

test("the apex over https and local dev serve the page", () => {
	assert.equal(to("https://myllra.io/"), null);
	assert.equal(to("http://localhost:8799/"), null);
});
