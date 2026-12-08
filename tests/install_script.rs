//! `install.sh`, run for real against a stand-in for `gh` that serves releases from a folder. The
//! "binaries" in those releases are small shell scripts, so they run on any machine, and a
//! stand-in for `uname` lets one machine play all four. No server and no database.

#![cfg(unix)]

use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};
use std::sync::atomic::{AtomicU32, Ordering};

use sha2::{Digest, Sha256, Sha512};

const TARGETS: [&str; 4] = [
    "aarch64-apple-darwin",
    "x86_64-apple-darwin",
    "x86_64-unknown-linux-musl",
    "aarch64-unknown-linux-musl",
];

/// Stands in for `gh`: `release list` prints `$RELEASES/tags`, and `release download TAG` copies
/// the files that `--pattern` names from `$RELEASES/TAG` to `--dir`. Each call goes to
/// `$RELEASES/calls`.
const GH: &str = r#"#!/bin/sh
echo "$*" >> "$RELEASES/calls"
case "$1 $2" in
"release list")
    cat "$RELEASES/tags"
    ;;
"release download")
    tag=$3
    shift 3
    dir=
    files=
    while [ $# -gt 0 ]; do
        case "$1" in
        --dir) dir=$2 ;;
        --pattern) files="$files $2" ;;
        esac
        shift 2
    done
    for file in $files; do
        cp "$RELEASES/$tag/$file" "$dir/" || exit 1
    done
    ;;
"attestation verify")
    if [ "$3" = "--help" ]; then
        [ "${ATTESTATION_UNSUPPORTED:-0}" != "1" ] || exit 1
        echo "Verify attestation"
        exit 0
    fi
    if [ "${ATTESTATION_FAIL:-0}" = "1" ]; then
        echo "attestation mismatch" >&2
        exit 1
    fi
    if [ "${ATTESTATION_UNAVAILABLE:-0}" = "1" ]; then
        echo "no attestations found for subject" >&2
        exit 1
    fi
    ;;
*)
    echo "the stand-in gh does not know: $*" >&2
    exit 1
    ;;
esac
"#;

/// A home folder, a folder of releases and a folder of stand-ins that goes first on `PATH`.
struct Machine {
    root: PathBuf,
    path: String,
}

impl Machine {
    /// A machine that `uname` reports as `os` on `arch`, with the releases `tags`, newest first.
    /// Each release of this client holds all four files and their sums.
    fn new(os: &str, arch: &str, tags: &[&str]) -> Machine {
        static NEXT: AtomicU32 = AtomicU32::new(0);
        let root = std::env::temp_dir().join(format!(
            "myllra-install-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::Relaxed)
        ));
        let _ = fs::remove_dir_all(&root);
        for dir in ["bin", "home", "releases"] {
            fs::create_dir_all(root.join(dir)).unwrap();
        }
        let machine = Machine {
            path: format!("{}:/usr/bin:/bin", root.join("bin").display()),
            root,
        };
        machine.program("bin/gh", GH);
        machine.program(
            "bin/uname",
            &format!(
                "#!/bin/sh\ncase \"$1\" in -s) echo {os} ;; -m) echo {arch} ;; *) exit 1 ;; esac\n"
            ),
        );
        fs::write(machine.root.join("releases/tags"), tags.join("\n") + "\n").unwrap();
        for tag in tags {
            if let Some(version) = tag.strip_prefix("v") {
                machine.release(version);
            }
        }
        machine
    }

    /// Writes an executable file under the machine's root.
    fn program(&self, name: &str, text: &str) {
        let path = self.root.join(name);
        fs::create_dir_all(path.parent().unwrap()).unwrap();
        fs::write(&path, text).unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o755)).unwrap();
    }

    /// The release `v<version>`: four files that each print their version and target, plus
    /// `SHA256SUMS` and `SHA512SUMS`.
    fn release(&self, version: &str) {
        self.release_named(version, "myllra");
    }

    /// Like [`Machine::release`], with the files named `<name>-<version>-<target>`: releases from
    /// before the rename call them `myller-`.
    fn release_named(&self, version: &str, name: &str) {
        let program = name;
        let dir = self.root.join("releases").join(format!("v{version}"));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let mut sums256 = String::new();
        let mut sums512 = String::new();
        for target in TARGETS {
            let name = format!("{program}-{version}-{target}");
            let text = format!("#!/bin/sh\necho \"{program} {version}\"\n# {target}\n");
            fs::write(dir.join(&name), &text).unwrap();
            let sum256: String = Sha256::digest(text.as_bytes())
                .iter()
                .map(|byte| format!("{byte:02x}"))
                .collect();
            let sum512: String = Sha512::digest(text.as_bytes())
                .iter()
                .map(|byte| format!("{byte:02x}"))
                .collect();
            sums256.push_str(&format!("{sum256}  {name}\n"));
            sums512.push_str(&format!("{sum512}  {name}\n"));
        }
        fs::write(dir.join("SHA256SUMS"), sums256).unwrap();
        fs::write(dir.join("SHA512SUMS"), sums512).unwrap();
    }

    fn home(&self) -> PathBuf {
        self.root.join("home")
    }

    fn installed(&self) -> PathBuf {
        self.home().join(".local/bin/myllra")
    }

    fn calls(&self) -> String {
        fs::read_to_string(self.root.join("releases/calls")).unwrap_or_default()
    }

    /// Runs `install.sh` with a clean environment, plus `vars`.
    fn install(&self, vars: &[(&str, &str)]) -> Run {
        let script = Path::new(env!("CARGO_MANIFEST_DIR")).join("install.sh");
        let mut command = Command::new("/bin/sh");
        command
            .arg(script)
            .env_clear()
            .env("PATH", &self.path)
            .env("HOME", self.home())
            .env("RELEASES", self.root.join("releases"));
        for (name, value) in vars {
            command.env(name, value);
        }
        Run(command.output().expect("run install.sh"))
    }
}

impl Drop for Machine {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.root);
    }
}

struct Run(Output);

impl Run {
    fn stdout(&self) -> String {
        String::from_utf8_lossy(&self.0.stdout).into_owned()
    }

    fn stderr(&self) -> String {
        String::from_utf8_lossy(&self.0.stderr).into_owned()
    }

    #[track_caller]
    fn ok(self) -> Run {
        assert!(
            self.0.status.success(),
            "install.sh failed\nstdout: {}\nstderr: {}",
            self.stdout(),
            self.stderr()
        );
        self
    }

    /// The one line a failure writes, without the `install: ` it starts with.
    #[track_caller]
    fn failure(&self) -> String {
        assert_eq!(self.0.status.code(), Some(1), "stdout: {}", self.stdout());
        let stderr = self.stderr();
        let line = stderr
            .strip_prefix("install: ")
            .unwrap_or_else(|| panic!("stderr does not start with \"install: \": {stderr}"));
        line.trim_end().to_owned()
    }
}

#[test]
fn each_machine_gets_the_file_built_for_it() {
    for (os, arch, target) in [
        ("Darwin", "arm64", "aarch64-apple-darwin"),
        ("Darwin", "x86_64", "x86_64-apple-darwin"),
        ("Linux", "x86_64", "x86_64-unknown-linux-musl"),
        ("Linux", "aarch64", "aarch64-unknown-linux-musl"),
    ] {
        let machine = Machine::new(os, arch, &["v0.3.0"]);
        machine.install(&[]).ok();
        let text = fs::read_to_string(machine.installed()).unwrap();
        assert!(
            text.ends_with(&format!("# {target}\n")),
            "{os} {arch}: {text}"
        );
        let mode = fs::metadata(machine.installed())
            .unwrap()
            .permissions()
            .mode();
        assert_eq!(mode & 0o777, 0o755, "{os} {arch}");
    }
}

#[test]
fn the_newest_release_is_installed() {
    let machine = Machine::new("Linux", "x86_64", &["v0.3.0", "v0.2.0"]);
    let run = machine.install(&[]).ok();
    assert!(
        run.stdout().starts_with("Installed myllra 0.3.0 at ")
            && run.stdout().contains("from the release v0.3.0."),
        "{}",
        run.stdout()
    );
    assert!(
        machine
            .calls()
            .contains("release download v0.3.0 --repo srcfl/myllra "),
        "{}",
        machine.calls()
    );
}

#[test]
fn myllra_version_picks_a_release_with_or_without_the_v() {
    for version in ["0.2.0", "v0.2.0"] {
        let machine = Machine::new("Darwin", "arm64", &["v0.3.0", "v0.2.0"]);
        let run = machine.install(&[("MYLLRA_VERSION", version)]).ok();
        assert!(
            run.stdout().starts_with("Installed myllra 0.2.0 at "),
            "{}",
            run.stdout()
        );
        assert!(
            !machine.calls().contains("release list"),
            "{}",
            machine.calls()
        );
    }
}

#[test]
fn myllra_install_dir_picks_the_folder() {
    let machine = Machine::new("Darwin", "arm64", &["v0.3.0"]);
    let dir = machine.root.join("elsewhere/bin");
    machine
        .install(&[("MYLLRA_INSTALL_DIR", dir.to_str().unwrap())])
        .ok();
    assert!(dir.join("myllra").is_file());
    assert!(!machine.installed().exists());
}

#[test]
fn the_old_name_links_to_the_new_file() {
    let machine = Machine::new("Linux", "x86_64", &["v0.4.0"]);
    let old = machine.home().join(".local/bin/myller");
    fs::create_dir_all(old.parent().unwrap()).unwrap();
    fs::write(&old, "#!/bin/sh\necho \"myller 0.3.1\"\n").unwrap();
    machine.install(&[]).ok();
    assert_eq!(fs::read_link(&old).unwrap(), PathBuf::from("myllra"));
    let said = Command::new(&old).arg("--version").output().unwrap();
    assert_eq!(String::from_utf8_lossy(&said.stdout), "myllra 0.4.0\n");
}

#[test]
fn myller_update_from_before_the_rename_still_installs() {
    // `myller update` in v0.3.x sets MYLLER_INSTALL_DIR and MYLLER_VERSION.
    let machine = Machine::new("Darwin", "arm64", &["v0.4.0", "v0.3.1"]);
    let dir = machine.root.join("old/bin");
    let run = machine
        .install(&[
            ("MYLLER_INSTALL_DIR", dir.to_str().unwrap()),
            ("MYLLER_VERSION", "0.4.0"),
        ])
        .ok();
    assert!(dir.join("myllra").is_file(), "{}", run.stdout());
    assert!(dir.join("myller").exists());
    assert!(
        run.stdout().starts_with("Installed myllra 0.4.0 at "),
        "{}",
        run.stdout()
    );
}

#[test]
fn a_release_from_before_the_rename_still_installs() {
    let machine = Machine::new("Linux", "aarch64", &["v0.3.1"]);
    machine.release_named("0.3.1", "myller");
    let run = machine.install(&[]).ok();
    assert!(
        run.stdout().starts_with("Installed myller 0.3.1 at "),
        "{}",
        run.stdout()
    );
    assert!(machine.installed().is_file());
}

#[test]
fn a_file_with_the_wrong_sum_is_not_installed() {
    let machine = Machine::new("Linux", "aarch64", &["v0.3.0"]);
    let file = machine
        .root
        .join("releases/v0.3.0/myllra-0.3.0-aarch64-unknown-linux-musl");
    fs::write(&file, "#!/bin/sh\necho tampered\n").unwrap();
    let run = machine.install(&[]);
    assert_eq!(
        run.failure(),
        "myllra-0.3.0-aarch64-unknown-linux-musl does not have the SHA-256 sum that SHA256SUMS \
         gives it; nothing was installed"
    );
    assert!(!machine.installed().exists());
}

#[test]
fn a_file_that_the_sums_do_not_list_is_not_installed() {
    let machine = Machine::new("Linux", "x86_64", &["v0.3.0"]);
    fs::write(machine.root.join("releases/v0.3.0/SHA256SUMS"), "").unwrap();
    let run = machine.install(&[]);
    assert!(run.failure().contains("does not list"), "{}", run.stderr());
    assert!(!machine.installed().exists());
}

#[test]
fn it_says_so_when_there_is_no_release_yet() {
    let machine = Machine::new("Darwin", "arm64", &[]);
    let run = machine.install(&[]);
    assert_eq!(
        run.failure(),
        "srcfl/myllra has no release of this myllra yet (no tag v*)"
    );
}

#[test]
fn it_says_so_when_there_is_no_file_for_the_machine() {
    let machine = Machine::new("FreeBSD", "amd64", &["v0.3.0"]);
    assert!(
        machine
            .install(&[])
            .failure()
            .starts_with("there is no myllra for FreeBSD;")
    );
    let machine = Machine::new("Linux", "riscv64", &["v0.3.0"]);
    assert!(
        machine
            .install(&[])
            .failure()
            .starts_with("there is no myllra for riscv64;")
    );
    assert_eq!(
        machine.calls(),
        "",
        "it asked gh before it knew the machine"
    );
}

#[test]
fn it_says_how_to_sign_in_until_there_is_a_config_file() {
    let machine = Machine::new("Darwin", "arm64", &["v0.3.0"]);
    let run = machine.install(&[]).ok();
    assert!(
        run.stdout()
            .contains("pbpaste | myllra login --url https://myller.launch.sourceful.dev"),
        "{}",
        run.stdout()
    );

    let config = machine.home().join(".config/myllra/config.toml");
    fs::create_dir_all(config.parent().unwrap()).unwrap();
    fs::write(&config, "url = \"https://myller.launch.sourceful.dev\"\n").unwrap();
    let run = machine.install(&[]).ok();
    assert!(!run.stdout().contains("myllra login"), "{}", run.stdout());
}

#[test]
fn it_says_when_the_folder_is_not_on_the_path() {
    let machine = Machine::new("Darwin", "arm64", &["v0.3.0"]);
    let run = machine.install(&[]).ok();
    assert!(
        run.stdout().contains("is not on your PATH"),
        "{}",
        run.stdout()
    );

    let path = format!(
        "{}:{}",
        machine.home().join(".local/bin").display(),
        machine.path
    );
    let run = machine.install(&[("PATH", &path)]).ok();
    assert!(!run.stdout().contains("PATH"), "{}", run.stdout());
    assert!(!run.stdout().contains("another myllra"), "{}", run.stdout());
}

#[test]
fn it_says_when_another_myllra_comes_first() {
    let machine = Machine::new("Darwin", "arm64", &["v0.3.0"]);
    machine.program(
        "cargo/bin/myllra",
        "#!/bin/sh\n[ \"$1\" = --version ] && echo \"myllra 0.1.0\"\n",
    );
    let cargo = machine.root.join("cargo/bin");
    let path = format!("{}:{}", cargo.display(), machine.path);
    let run = machine.install(&[("PATH", &path)]).ok();
    let out = run.stdout();
    assert!(
        out.contains(&format!(
            "another myllra first: {}/myllra\n",
            cargo.display()
        )),
        "{out}"
    );
    assert!(out.contains("cargo uninstall myllra"), "{out}");
}

#[test]
fn the_readme_the_script_and_the_mcp_instructions_give_the_same_line() {
    let line = myllra::server::mcp::INSTALL_LINE;
    assert!(include_str!("../README.md").contains(line));
    assert!(include_str!("../install.sh").contains(line));
    assert!(myllra::server::mcp::INSTRUCTIONS.contains(&format!("`{line}`")));
}

#[test]
fn sha512_tamper_and_attestation_failures_abort_install() {
    let machine = Machine::new("Linux", "x86_64", &["v0.3.0"]);
    fs::write(
        machine.root.join("releases/v0.3.0/SHA512SUMS"),
        "0000  myllra-0.3.0-x86_64-unknown-linux-musl\n",
    )
    .unwrap();
    let run = machine.install(&[]);
    assert!(
        run.failure().contains("does not have the SHA-512 sum"),
        "{}",
        run.stderr()
    );
    assert!(!machine.installed().exists());

    let machine = Machine::new("Linux", "x86_64", &["v0.3.0"]);
    let run = machine.install(&[("ATTESTATION_FAIL", "1")]);
    assert!(
        run.failure()
            .contains("build provenance attestation failed"),
        "{}",
        run.stderr()
    );
    assert!(!machine.installed().exists());

    machine
        .install(&[("ATTESTATION_FAIL", "1"), ("MYLLRA_SKIP_ATTESTATION", "1")])
        .ok();
    assert!(machine.installed().is_file());
}

#[test]
fn releases_without_sha512sums_still_install_via_sha256_and_attestation() {
    let machine = Machine::new("Darwin", "arm64", &["v0.3.0"]);
    fs::remove_file(machine.root.join("releases/v0.3.0/SHA512SUMS")).unwrap();
    machine.install(&[]).ok();
    assert!(machine.installed().is_file());
}

#[test]
fn missing_attestation_warns_by_default_and_fails_when_required() {
    let machine = Machine::new("Linux", "x86_64", &["v0.3.0"]);
    let run = machine.install(&[("ATTESTATION_UNAVAILABLE", "1")]).ok();
    assert!(
        run.stderr()
            .contains("warning: no GitHub build attestation available"),
        "{}",
        run.stderr()
    );
    assert!(machine.installed().is_file());

    let strict = Machine::new("Linux", "x86_64", &["v0.3.0"]);
    let run = strict.install(&[
        ("ATTESTATION_UNAVAILABLE", "1"),
        ("MYLLRA_REQUIRE_ATTESTATION", "1"),
    ]);
    assert!(
        run.failure()
            .contains("build provenance attestation failed"),
        "{}",
        run.stderr()
    );
    assert!(!strict.installed().exists());
}

#[test]
fn required_attestation_needs_a_github_cli_that_can_verify_it() {
    let machine = Machine::new("Linux", "x86_64", &["v0.3.0"]);
    let run = machine.install(&[
        ("ATTESTATION_UNSUPPORTED", "1"),
        ("MYLLRA_REQUIRE_ATTESTATION", "1"),
    ]);
    assert!(
        run.failure()
            .contains("update gh to verify build provenance")
    );
    assert!(!machine.installed().exists());
}

#[test]
fn conflicting_attestation_settings_are_rejected() {
    let machine = Machine::new("Linux", "x86_64", &["v0.3.0"]);
    let run = machine.install(&[
        ("MYLLRA_SKIP_ATTESTATION", "1"),
        ("MYLLRA_REQUIRE_ATTESTATION", "1"),
    ]);
    assert!(run.failure().contains("choose either"));
    assert!(machine.calls().is_empty());
}

#[test]
fn a_release_with_the_wrong_version_leaves_the_previous_install_in_place() {
    let machine = Machine::new("Linux", "x86_64", &["v0.3.0", "v0.2.0"]);
    machine.install(&[("MYLLRA_VERSION", "0.2.0")]).ok();
    let before = fs::read(machine.installed()).unwrap();
    let file = "myllra-0.3.0-x86_64-unknown-linux-musl";
    let release = machine.root.join("releases/v0.3.0");
    let payload = b"#!/bin/sh\necho 'myllra 0.1.0'\n";
    fs::write(release.join(file), payload).unwrap();
    fs::write(
        release.join("SHA256SUMS"),
        format!("{:x}  {file}\n", Sha256::digest(payload)),
    )
    .unwrap();
    fs::write(
        release.join("SHA512SUMS"),
        format!("{:x}  {file}\n", Sha512::digest(payload)),
    )
    .unwrap();
    let run = machine.install(&[]);
    assert!(run.failure().contains("does not report version 0.3.0"));
    assert_eq!(fs::read(machine.installed()).unwrap(), before);
}
