/** How to install on an iPhone or iPad, where no button of ours can. */
export function InstallGuide({ first }: { first?: boolean }) {
  return (
    <aside class="guide">
      <b>{first ? "On an iPhone or iPad, install it first" : "Install it on your Home Screen"}</b>
      <ol>
        <li>Tap <b>Share</b> in Safari's bar.</li>
        <li>Choose <b>Add to Home Screen</b>.</li>
        <li>Open Myllra from there{first ? ", and sign in" : ""}.</li>
      </ol>
      <p class="dim">Notifications work only in the installed app, and it keeps its own sign-in.</p>
    </aside>
  );
}
