package executor

import v1 "github.com/getsphericon/integrations/gen/integration/v1"

// addressee is what every request names: a provider, and the version of the settings in the request.
type addressee interface {
	GetProviderId() string
	GetSettingsVersion() uint32
}

type accountRequest interface{ GetAccount() *v1.Account }

// The functions below are the values of operation.to. The first four hold the account of a request to what its
// operation takes, and nothing else in this package does.

// reachedAccount is the account of a request that acts on it, by its credentials or its grant. The id may be missing
// beside credentials.
func reachedAccount[Request accountRequest](req Request) (addressee, bool) {
	account := req.GetAccount()
	switch account.GetAccess().(type) {
	case *v1.Account_Credentials:
		return account, true
	case *v1.Account_Oauth:
		return account, account.GetId() != ""
	default:
		return account, false
	}
}

// knownAccount is the account of a request whose adapter works on the account by its id.
func knownAccount[Request accountRequest](req Request) (addressee, bool) {
	account, valid := reachedAccount(req)
	return account, valid && req.GetAccount().GetId() != ""
}

// authorizingAccount is the account of a request about a grant.
func authorizingAccount[Request accountRequest](req Request) (addressee, bool) {
	account := req.GetAccount()
	_, byClient := account.GetAccess().(*v1.Account_OauthClient)
	return account, byClient && account.GetId() != ""
}

// callbackAccount is the account a callback is about. A Data source without an account verifies its callbacks by
// settings alone.
func callbackAccount[Request accountRequest](req Request) (addressee, bool) {
	account := req.GetAccount()
	switch account.GetAccess().(type) {
	case nil, *v1.Account_Credentials:
		return account, true
	case *v1.Account_OauthClient:
		return account, account.GetId() != ""
	default:
		return account, false
	}
}

// noAccount is for a request about a provider's settings or events, which no account is asked for.
func noAccount[Request addressee](req Request) (addressee, bool) { return req, true }
