package api4ovdb

import "github.com/sneat-co/sneat-go-core/apicore"

// seams for testing (same pattern as api4trackus)
var (
	verifyAuthenticatedRequestAndDecodeBody = apicore.VerifyAuthenticatedRequestAndDecodeBody
	verifyRequestAndCreateUserContext       = apicore.VerifyRequestAndCreateUserContext
)
