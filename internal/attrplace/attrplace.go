// Package attrplace has the one word that provider and core share about a schema.
// Neither of them imports the other.
package attrplace

// Place is what a schema says about one place in a resource's state: who can
// decide what is there.
type Place struct {
	// Named is set for an attribute or a block of the schema. Anything else is a
	// key of a map, or inside a value that the schema says no more about. Then
	// Computed, Required and Owned are those of the attribute it is in.
	Named bool

	Computed bool // the provider can decide it, if nobody else does
	Required bool // it can't be taken out
	Many     bool // it is a list or a set
	Set      bool // the order of its elements says nothing

	// Owned is set if only the provider can set it. That is so for everything in
	// an attribute that only the provider can set.
	Owned bool
}

// Placer is the schema of one type of resource. The path of a place has the index
// of a list element and the key of a map as a segment.
//
// It is asked about the attribute that a path leads to, and not about the one at
// the top of it: an object that the provider can decide as a whole can have an
// attribute in it that only an author can set.
type Placer interface {
	Place(path string) Place
}
