package svcunit

import "github.com/srcfl/myllra/internal/cli/cmdenv"

// Spec is one service to install.
type Spec struct {
	Label string
	// Description is what runs, such as "Myllra keeper".
	Description string
	BinaryPath  string
	// Args are the arguments after the binary, such as keeper run --config /abs/keeper.toml.
	Args []string
	// LogDir is where launchd writes <LogName>.stdout.log and <LogName>.stderr.log.
	LogDir       string
	LogName      string
	Home         string
	PathEnv      string
	MyllraConfig *string
}

func ValidateLabel(label string) error                 { panic("not ported: services") }
func LabelOr(flag *string, def string) (string, error) { panic("not ported: services") }
func ForThisBinary(env cmdenv.Env, label, description string, args []string, logDir, logName string) (Spec, error) {
	panic("not ported: services")
}
func (s *Spec) Render() string                                   { panic("not ported: services") }
func BuildServicePathEnv(home string, existing *string) string   { panic("not ported: services") }
func ServiceFilePath(home, label string) string                  { panic("not ported: services") }
func RenderLaunchdPlist(s *Spec) string                          { panic("not ported: services") }
func RenderSystemdUnit(s *Spec) string                           { panic("not ported: services") }
func Absolutize(path string, env cmdenv.Env) (string, error)     { panic("not ported: services") }
func Install(r *cmdenv.Run, s *Spec, dryRun, noLoad bool) error  { panic("not ported: services") }
func Uninstall(r *cmdenv.Run, label string, noUnload bool) error { panic("not ported: services") }
