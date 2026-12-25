/** Of a long list, only what is near the screen is in the page: the browser lays out every row there,
 * and with thousands of them each change takes longer than a frame. */

/** How near its end the screen may come before the window moves, and how far it then reaches. */
export const near = 1200;
export const far = 2400;

/** The height of a row that has not been in the page yet. */
const guess = 64;

/** The rows [from, to) of n to have in the page, when the lower end of the screen is `up` above the
 * end of the list. */
export function windowAt(n: number, height: (i: number) => number | undefined, up: number, screen: number): [number, number] {
  let i = n;
  let at = 0;
  for (let h = 0; i > 1 && at + (h = height(i - 1) ?? guess) <= up - far; i--) at += h;
  const to = i;
  while (i > 0 && at < up + screen + far) at += height(--i) ?? guess;
  return [i, to];
}

/** The height of the rows from i to the end. */
export function heightFrom(i: number, n: number, height: (i: number) => number | undefined): number {
  let sum = 0;
  for (; i < n; i++) sum += height(i) ?? guess;
  return sum;
}
