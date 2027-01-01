package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/attrplace"
	"github.com/ubiquex/ubiquex/internal/elements"
)

// Drift is what differs between two states of one resource, without what says
// nothing: a value that is only written differently (FilterNormalizationNoise).
type Drift struct {
	Before, After map[string]json.RawMessage

	// ServerSet are the attributes that differ and that only the provider can set,
	// such as an etag. They are not in Before and After: nobody has to have done
	// anything, and there is nothing to keep or to undo.
	ServerSet []string

	// Another are those that say that this is not the same thing any more, but one
	// that was made in its place (madeAnew). Then ServerSet is empty, and all that
	// differs is in Before and After.
	Another []string
}

// None reports whether nothing differs that anybody can have done.
func (d Drift) None() bool { return len(d.Before) == 0 && len(d.After) == 0 }

// DriftBetween sorts what DiffAttributes found for a resource of type typ.
func DriftBetween(typ string, before, after map[string]json.RawMessage, resourceSchema any) Drift {
	before, after = FilterNormalizationNoise(before, after, resourceSchema)
	d := Drift{Before: before, After: after}
	schema, ok := resourceSchema.(attrplace.Placer)
	if !ok {
		return d
	}
	if d.Another = madeAnew(schema, typ, before, after); len(d.Another) == 0 {
		d.ServerSet = providerSets(before, after, resourceSchema)
	}
	return d
}

// AnotherThing says that what is at addr is another thing than the one that the
// ledger has, by the attributes another.
func AnotherThing(addr Address, another []string) string {
	return fmt.Sprintf("%s is not the one that the ledger has any more: it has another value for %s, which is given to a thing once. So that one is gone, and another was made under the same name", addr, strings.Join(another, " and "))
}

// madeAnew lists the attributes that say that the thing before is gone, and that the
// one after was made under the same name: its own ID, or when it was made. A server
// gives a thing those once. No schema says which attributes they are, so it goes by
// their names, and only where they are about the thing itself: at the top of its
// state, or in what an API puts around that. In a list of other things an ID is
// theirs.
//
// Only what nobody but the provider can set is looked at. Any other attribute that
// differs is drift by itself.
func madeAnew(schema attrplace.Placer, typ string, before, after map[string]json.RawMessage) []string {
	var found []string
	var walk func(path string, a, b any)
	walk = func(path string, a, b any) {
		if a == nil || b == nil {
			return // it was not known before, or is not now
		}
		if x, ok := plainObject(a); ok {
			if y, ok := plainObject(b); ok {
				for _, k := range sortedKeys(x) {
					walk(attrpath.Join(path, k), x[k], y[k])
				}
			}
			return
		}
		if x, ok := a.([]any); ok {
			// Terraform's providers have a single object as a list of one.
			if y, ok := b.([]any); ok && len(x) == 1 && len(y) == 1 {
				walk(attrpath.Join(path, "0"), x[0], y[0])
			}
			return
		}
		if namesTheThing(path, typ) && !elements.IsZero(a) && !elements.IsZero(b) && !sameMoment(a, b) &&
			ownedOnly(schema, path, a) && !reflect.DeepEqual(a, b) {
			found = append(found, path)
		}
	}
	for _, path := range sortedPaths(before, after) {
		walk(path, decodeSide(before, path), decodeSide(after, path))
	}
	return found
}

// around are the objects in which an API has what it says of the thing itself.
var around = []string{"metadata", "properties", "systemdata"}

var onceGiven = []string{
	"id", "uid", "uuid", "guid", "arn", "uniqueid", "numericid", "internalid", "generatedid", "objectid", "resourceid", "resourceguid", "nodeid",
	"created", "createdat", "createdon", "createddate", "createdtime", "createdtimestamp", "createdatetime",
	"createtime", "createdate", "createtimestamp", "creationtime", "creationdate", "creationtimestamp", "creationdatetime",
	"timecreated", "datecreated",
}

// namesTheThing reports whether the attribute at path has a name by which a thing of
// type typ can be told from another.
func namesTheThing(path, typ string) bool {
	keys, err := attrpath.Split(path)
	if err != nil || len(keys) == 0 {
		return false
	}
	last := plainName(keys[len(keys)-1])
	for i, k := range keys[:len(keys)-1] {
		if _, err := strconv.Atoi(k); err == nil && i > 0 {
			continue
		}
		if !slices.Contains(around, plainName(k)) {
			return false
		}
	}
	if slices.Contains(onceGiven, last) {
		return true
	}
	// The instance_id of an aws_ec2_instance, and the group_id of an
	// aws_ec2_security_group. The owner_id of either is somebody else's.
	for _, suffix := range []string{"id", "arn", "uid", "uuid", "guid"} {
		of, ok := strings.CutSuffix(last, suffix)
		if !ok || of == "" {
			continue
		}
		words := strings.Split(strings.ToLower(typ), "_")
		for i := 1; i < len(words); i++ {
			if strings.Join(words[i:], "") == of {
				return true
			}
		}
	}
	return false
}

func plainName(key string) string {
	return strings.ToLower(strings.ReplaceAll(key, "_", ""))
}

// sameMoment reports whether a and b are one time that is written in two ways.
func sameMoment(a, b any) bool {
	x, xOK := a.(string)
	y, yOK := b.(string)
	if !xOK || !yOK {
		return false
	}
	s, err := time.Parse(time.RFC3339, x)
	if err != nil {
		return false
	}
	t, err := time.Parse(time.RFC3339, y)
	return err == nil && s.Equal(t)
}
