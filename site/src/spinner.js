// The braille spinner from Sourceful's design system marks a message that waits for a person.
// It stands still on frame 0 when the reader asks for less motion.
const frames = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏";
const spinners = document.querySelectorAll(".spin");
const still = window.matchMedia("(prefers-reduced-motion: reduce)");
let frame = 0;

if (spinners.length > 0) {
	setInterval(() => {
		if (still.matches || document.hidden) return;
		frame = (frame + 1) % frames.length;
		for (const spinner of spinners) spinner.textContent = frames[frame];
	}, 80);
}
