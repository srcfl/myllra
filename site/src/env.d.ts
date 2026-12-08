declare module "*?raw" {
	const content: string;
	export default content;
}

interface ImportMeta {
	readonly env: { readonly DEV: boolean };
}
