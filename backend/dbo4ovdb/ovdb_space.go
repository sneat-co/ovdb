package dbo4ovdb

// OvdbSpaceDbo is the OVDB space module document at /spaces/{spaceID}/ext/ovdb.
// It currently stores nothing itself — grants live in the "grants" sub-collection —
// but is required by the dal4spaceus module space worker machinery.
type OvdbSpaceDbo struct {
}

// Validate returns an error if the record is not valid.
func (v *OvdbSpaceDbo) Validate() error {
	return nil
}
