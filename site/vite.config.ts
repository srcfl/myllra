import { cloudflare } from "@cloudflare/vite-plugin";
import { defineConfig } from "vite";

export default defineConfig({
	plugins: [cloudflare()],
	// The Worker imports ../install.sh, which sits outside this folder.
	server: { fs: { allow: [".."] } },
});
