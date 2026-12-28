package core

import (
	"regexp"
	"strings"
)

var wordsOfAName = regexp.MustCompile(`[A-Z]+[a-z0-9]*|[a-z0-9]+`)

var (
	secretWords = map[string]bool{
		"password": true, "passwd": true, "passphrase": true, "passcode": true, "pwd": true, "pass": true,
		"secret": true, "token": true, "credential": true, "jwt": true, "authorization": true, "cookie": true, "dsn": true,
		"apikey": true, "accesskey": true, "secretkey": true, "privatekey": true, "authkey": true, "authtoken": true, "accesstoken": true, "clientsecret": true,
	}
	// secretPairs are what makes a key, or a connection string, a secret one.
	// The ID of a key, or its name, is none.
	secretPairs = map[string]string{
		"access": "key", "api": "key", "app": "key", "application": "key", "auth": "key", "account": "key", "client": "key", "encryption": "key",
		"license": "key", "master": "key", "private": "key", "service": "key", "shared": "key", "signing": "key", "ssh": "key", "storage": "key", "connection": "string",
	}
	// about are the last words of a name that is about a secret and doesn't
	// hold it: token_url, shared_credentials_files.
	about = map[string]bool{
		"url": true, "uri": true, "endpoint": true, "file": true, "path": true, "dir": true, "directory": true, "name": true,
		"type": true, "ttl": true, "duration": true, "lifetime": true, "second": true, "region": true, "length": true,
	}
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
	if len(words) == 0 || about[words[len(words)-1]] {
		return false
	}
	for i, w := range words {
		if secretWords[w] {
			return true
		}
		if i+1 < len(words) && secretPairs[w] != "" && secretPairs[w] == words[i+1] {
			// An access key's ID is one half of a login, and is kept out too.
			return i+2 == len(words) || w == "access"
		}
	}
	return false
}
