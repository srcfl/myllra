import { bindings, defineConfig } from "cf/config";
import * as entrypoint from "./src/worker.ts" with { type: "cf-worker" };

// myllra.io serves the landing page. The other names here are reserved: the Worker sends them to
// the apex, so no organisation can take them. <org>.myllra.io servers are grey-cloud CNAMEs to the
// launcher cluster and must never be listed here.
const reserved = ["www", "app", "api", "mcp", "docs", "status", "admin", "team"];

export default defineConfig({
	worker: {
		name: "myllra-site",
		compatibilityDate: "2026-12-01",
		entrypoint,
		domains: ["myllra.io", ...reserved.map((name) => `${name}.myllra.io`)],
		workersDev: false,
		previewUrls: false,
		assets: {
			// The Worker answers first: it redirects reserved names and serves /install.sh.
			runWorkerFirst: true,
			htmlHandling: "auto-trailing-slash",
			notFoundHandling: "none",
		},
		env: {
			ASSETS: bindings.assets(),
		},
	},
});
