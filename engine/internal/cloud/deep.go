package cloud

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
)

// Google refuses to put a folder in the bin that has more than a few levels
// of folders in it ("appNotAuthorizedToChild", though the app made all of
// them). Such a folder goes there in parts: a folder too far down is taken
// out, put in the bin by itself and marked with where it belongs. In Recently
// Deleted the parts don't show, and Restore puts them back in.

// trashLevels is how many levels of folders inside a folder Google accepts.
const trashLevels = 4

// The marks. Only this app sees them.
const (
	markOf     = "locklingPartOf" // ID of the deleted folder
	markParent = "locklingParent" // ID of the folder it was in
	markGone   = "locklingGone"   // it was in the bin already
	markCount  = "locklingParts"  // on the deleted folder: how many parts it has
)

func tooDeep(err error) bool {
	var ge *googleapi.Error
	if !errors.As(err, &ge) {
		return false
	}
	for _, e := range ge.Errors {
		if e.Reason == "appNotAuthorizedToChild" {
			return true
		}
	}
	return false
}

type folder struct {
	id, parent string
	gone       bool
	kids       []*folder
}

// TrashFolder puts a folder in the bin, however deep it is.
func (d *Drive) TrashFolder(ctx context.Context, id string) error {
	err := d.trash(ctx, id)
	if !tooDeep(err) {
		return err
	}
	f, err := d.svc.Files.Get(id).Fields("parents").Context(ctx).Do()
	if err != nil {
		return err
	}
	if len(f.Parents) == 0 {
		return errors.New("the folder isn't in the drive any more")
	}
	top := &folder{id: id}
	if err := d.folders(ctx, top); err != nil {
		return err
	}
	var parts []*folder
	cut(top, &parts)
	// From a delete that broke off.
	before, err := d.parts(ctx, id)
	if err != nil {
		return err
	}
	for _, p := range parts { // the deepest first
		up := &drive.File{Trashed: true, AppProperties: map[string]string{markOf: id, markParent: p.parent}}
		if p.gone {
			up.AppProperties[markGone] = "1"
		}
		if _, err := d.svc.Files.Update(p.id, up).AddParents(f.Parents[0]).RemoveParents(p.parent).Fields("id").Context(ctx).Do(); err != nil {
			return fmt.Errorf("put a part of the folder in the bin: %w", err)
		}
	}
	_, err = d.svc.Files.Update(id, &drive.File{Trashed: true, AppProperties: map[string]string{markCount: strconv.Itoa(len(parts) + len(before))}}).
		Fields("id").Context(ctx).Do()
	return err
}

func (d *Drive) trash(ctx context.Context, id string) error {
	_, err := d.svc.Files.Update(id, &drive.File{Trashed: true}).Fields("id").Context(ctx).Do()
	return err
}

// folders finds the folders inside top, also those in the bin: they count.
func (d *Drive) folders(ctx context.Context, top *folder) error {
	level := []*folder{top}
	for len(level) > 0 {
		var next []*folder
		for _, f := range level {
			call := d.svc.Files.List().Q("'" + f.id + "' in parents and mimeType = '" + folderMime + "'").
				PageSize(1000).Fields("nextPageToken, files(id,trashed)")
			err := call.Pages(ctx, func(l *drive.FileList) error {
				for _, k := range l.Files {
					kid := &folder{id: k.Id, parent: f.id, gone: k.Trashed}
					f.kids = append(f.kids, kid)
					next = append(next, kid)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		level = next
	}
	return nil
}

// cut takes out what makes f too deep, deepest first, and returns how many
// levels of folders are left in it.
func cut(f *folder, parts *[]*folder) int {
	deep := 0
	for _, k := range f.kids {
		n := cut(k, parts) + 1
		if n > trashLevels {
			*parts = append(*parts, k)
			continue
		}
		deep = max(deep, n)
	}
	return deep
}

// parts lists the parts a deleted folder went to the bin in.
func (d *Drive) parts(ctx context.Context, id string) ([]*drive.File, error) {
	var out []*drive.File
	q := fmt.Sprintf("trashed = true and appProperties has { key='%s' and value='%s' }", markOf, id)
	err := d.svc.Files.List().Q(q).PageSize(1000).Fields("nextPageToken, files(id,parents,appProperties)").
		Pages(ctx, func(l *drive.FileList) error {
			out = append(out, l.Files...)
			return nil
		})
	return out, err
}

// putIn puts a part back into the folder it was in, if that is there.
func (d *Drive) putIn(ctx context.Context, f *drive.File) error {
	to := f.AppProperties[markParent]
	if to == "" {
		return nil
	}
	// The library sends the nulls only if the map itself is sent.
	up := &drive.File{ForceSendFields: []string{"Trashed", "AppProperties"}}
	up.Trashed, _ = strconv.ParseBool(f.AppProperties[markGone])
	for _, k := range []string{markOf, markParent, markGone} {
		if _, ok := f.AppProperties[k]; ok {
			up.NullFields = append(up.NullFields, "AppProperties."+k)
		}
	}
	call := d.svc.Files.Update(f.Id, up).Fields("id").Context(ctx)
	if dir, err := d.svc.Files.Get(to).Fields("id").Context(ctx).Do(); err == nil && dir.Id == to {
		if len(f.Parents) > 0 && f.Parents[0] != to {
			call = call.AddParents(to).RemoveParents(f.Parents[0])
		}
	} else if err != nil && !isNotFound(err) {
		return err
	} // else the folder is gone for good, and the part stays next to it
	_, err := call.Do()
	return err
}

// whole puts the parts back into a folder that came out of the bin, or an
// item that is a part itself into its folder.
func (d *Drive) whole(ctx context.Context, id string) error {
	f, err := d.svc.Files.Get(id).Fields("id,mimeType,parents,appProperties").Context(ctx).Do()
	if err != nil {
		return err
	}
	if f.MimeType != folderMime {
		return nil
	}
	if f.AppProperties[markOf] != "" {
		return d.putIn(ctx, f)
	}
	want, _ := strconv.Atoi(f.AppProperties[markCount])
	if want == 0 {
		return nil
	}
	// Google's search finds something new only after a moment.
	done := map[string]bool{}
	var errs []error
	for _, wait := range append([]time.Duration{0}, partWaits...) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		parts, err := d.parts(ctx, id)
		if err != nil {
			return err
		}
		for _, p := range parts {
			if !done[p.Id] {
				done[p.Id] = true
				errs = append(errs, d.putIn(ctx, p))
			}
		}
		if len(done) >= want {
			break
		}
	}
	if err := errors.Join(errs...); err != nil || len(done) < want {
		return err // Rejoin sees to what is missing
	}
	_, err = d.svc.Files.Update(id, &drive.File{ForceSendFields: []string{"AppProperties"}, NullFields: []string{"AppProperties." + markCount}}).
		Fields("id").Context(ctx).Do()
	return err
}

var partWaits = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// Rejoin puts a part that is still in the bin back into its folder, if that
// is out of the bin again: Restore didn't find the part, or broke off.
func (d *Drive) Rejoin(ctx context.Context, id, of string) (bool, error) {
	top, err := d.svc.Files.Get(of).Fields("trashed").Context(ctx).Do()
	if err != nil || top.Trashed {
		if isNotFound(err) {
			err = nil
		}
		return false, err
	}
	f, err := d.svc.Files.Get(id).Fields("id,parents,trashed,appProperties").Context(ctx).Do()
	if err != nil {
		return false, err
	}
	if !f.Trashed || f.AppProperties[markOf] != of {
		return true, nil // done meanwhile
	}
	return true, d.putIn(ctx, f)
}
