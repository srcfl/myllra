package extoauth

import "testing"

// What authenticate_db_test.go uses of this package's tests. That file is package extoauth_test,
// since testkit imports server, which imports this package.

type IdP = idp

var TestNow = testNow

func NewIdP(t *testing.T) *IdP                                        { return newIdP(t) }
func (p *idp) Sign(t *testing.T, alg string, c map[string]any) string { return p.sign(t, alg, c) }
func (p *idp) Register(token string, body map[string]any)             { p.register(token, body) }
func IdPConfig(p *IdP) Config                                         { return idpCfg(p) }
func IdPClaims(p *IdP) map[string]any                                 { return idpClaims(p) }
func With(base, changes map[string]any) map[string]any                { return with(base, changes) }
