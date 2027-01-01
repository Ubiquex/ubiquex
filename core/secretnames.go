package core

import (
	"regexp"
	"strings"
)

var wordsOfAName = regexp.MustCompile(`[A-Z]+[a-z0-9]*|[a-z0-9]+`)

var (
	secretWords = map[string]bool{
		"password": true, "passwd": true, "passphrase": true, "passcode": true, "pwd": true, "pass": true,
		"secret": true, "token": true, "credential": true, "jwt": true, "pat": true, "authorization": true, "cookie": true, "dsn": true,
		"apikey": true, "accesskey": true, "secretkey": true, "privatekey": true, "authkey": true, "authtoken": true, "accesstoken": true, "clientsecret": true,
	}
	// secretPairs are what makes a key, or a connection string, a secret one.
	// The ID of a key, or its name, is none.
	secretPairs = map[string]string{
		"access": "key", "api": "key", "app": "key", "application": "key", "auth": "key", "account": "key", "client": "key", "encryption": "key", "hmac": "key",
		"license": "key", "master": "key", "private": "key", "service": "key", "shared": "key", "signing": "key", "ssh": "key", "storage": "key", "connection": "string",
	}
	// about are the last words of a name that is about a secret and doesn't
	// hold it: token_url, shared_credentials_files, password_policy.
	about = map[string]bool{
		"url": true, "uri": true, "endpoint": true, "file": true, "path": true, "dir": true, "directory": true, "name": true,
		"type": true, "ttl": true, "duration": true, "lifetime": true, "second": true, "region": true, "length": true,
		"arn": true, "host": true, "server": true, "source": true, "process": true, "provider": true, "engine": true, "mode": true, "format": true, "algorithm": true,
		"audience": true, "issuer": true, "scope": true, "profile": true, "policy": true, "authentication": true, "prefix": true, "version": true,
		"expiry": true, "expiration": true, "age": true,
	}
	// writtenAs are last words that say in which form a key is there.
	writtenAs = map[string]bool{"pem": true, "base64": true, "b64": true, "data": true, "json": true, "value": true, "content": true}
)

// namesASecret reports whether the name of a setting says that it is a
// secret.
func namesASecret(name string) bool {
	words := wordsOfAName.FindAllString(name, -1)
	for i, w := range words {
		words[i] = strings.ToLower(w)
		if !strings.HasSuffix(words[i], "ss") {
			words[i] = strings.TrimSuffix(words[i], "s")
		}
	}
	for len(words) > 1 && writtenAs[words[len(words)-1]] {
		words = words[:len(words)-1]
	}
	if len(words) == 0 || about[words[len(words)-1]] {
		return false
	}
	// The ID of a token or a key is none. That of an access key is one half of a
	// login, and the secret_id of an AppRole is what it logs in with.
	if words[len(words)-1] == "id" {
		return len(words) == 2 && words[0] == "secret" || len(words) > 2 && words[len(words)-3] == "access" && words[len(words)-2] == "key"
	}
	for i, w := range words {
		if secretWords[w] {
			return true
		}
		if i+1 < len(words) && secretPairs[w] != "" && secretPairs[w] == words[i+1] {
			return i+2 == len(words) || w == "access"
		}
	}
	return false
}
