// A copy button on each code block marked data-copy.
for (const pre of document.querySelectorAll("pre[data-copy]")) {
	const button = document.createElement("button");
	button.type = "button";
	button.className = "copy";
	button.textContent = "Copy";
	button.setAttribute("aria-label", "Copy to clipboard");
	button.addEventListener("click", async () => {
		try {
			await navigator.clipboard.writeText(pre.querySelector("code")?.textContent ?? "");
			button.textContent = "Copied";
		} catch {
			button.textContent = "Select and copy";
		}
		setTimeout(() => (button.textContent = "Copy"), 1600);
	});
	pre.append(button);
}
