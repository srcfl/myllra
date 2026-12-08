import { env } from "cloudflare:workers";
// One file: the same install.sh as the repository root, bundled at build time.
import installScript from "../../install.sh?raw";
import { redirectFor } from "./route.ts";

const SECURITY_HEADERS: Record<string, string> = {
	"X-Content-Type-Options": "nosniff",
	"Referrer-Policy": "strict-origin-when-cross-origin",
	"Strict-Transport-Security": "max-age=31536000",
	"Permissions-Policy": "camera=(), microphone=(), geolocation=()",
};

// Vite's dev server injects inline styles, so the policy applies to built pages only.
const CSP =
	"default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; font-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

function redirect(location: string): Response {
	return new Response(null, { status: 301, headers: { Location: location } });
}

function secure(response: Response): Response {
	const out = new Response(response.body, response);
	for (const [name, value] of Object.entries(SECURITY_HEADERS)) out.headers.set(name, value);
	if (!import.meta.env.DEV) out.headers.set("Content-Security-Policy", CSP);
	return out;
}

export default {
	async fetch(request: Request): Promise<Response> {
		const url = new URL(request.url);
		const location = redirectFor(url);
		if (location) return redirect(location);

		if (url.pathname === "/install.sh") {
			if (request.method !== "GET" && request.method !== "HEAD") {
				return new Response(null, { status: 405, headers: { Allow: "GET, HEAD" } });
			}
			return secure(
				new Response(request.method === "HEAD" ? null : installScript, {
					headers: {
						"Content-Type": "text/plain; charset=utf-8",
						"Cache-Control": "public, max-age=300",
					},
				}),
			);
		}

		return secure(await env.ASSETS.fetch(request));
	},
} satisfies ExportedHandler;
