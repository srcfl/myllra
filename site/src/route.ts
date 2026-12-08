export const APEX = "myllra.io";

// Where a request on a reserved name goes, or null when this host serves the page.
// Reserved names go to the apex; only www keeps the path. Plain http on the apex moves to https.
export function redirectFor(url: URL): string | null {
	const host = url.hostname;
	if (host === `www.${APEX}`) return `https://${APEX}${url.pathname}${url.search}`;
	if (host.endsWith(`.${APEX}`)) return `https://${APEX}/`;
	if (host === APEX && url.protocol === "http:") return `https://${APEX}${url.pathname}${url.search}`;
	return null;
}
