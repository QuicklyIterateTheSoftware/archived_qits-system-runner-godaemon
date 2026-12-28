package volumes

import (
	"context"
	"regexp"
	"strconv"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/names"
)

// The pnpm stores of a node (qits-5495). A request keeps its store in its own
// directory, since pnpm hard-links packages from there and a link crosses no
// mount. So the store is handed on: a purged request's store becomes its
// repository's, without the files that request did not install, and the next
// request of the repository starts with links to it. There is one store per
// repository and it holds what the last request used, so it does not grow.
//
// All of it is a saving only: a request whose store could not be handed on
// downloads its packages.

// Stores holds the stores, one directory per repository; no work key begins
// with a '.'.
const Stores = Root + "/.pnpm"

// StoreUnused is the age at which the store of a repository without requests
// goes.
const StoreUnused = 24 * time.Hour

var requestKey = regexp.MustCompile(`^rel-([a-z0-9]+)-rr-[0-9]+$`)

// storeOf is the name of the store of workKey's repository: the prefix of its
// requests. "" for a key of nothing else.
func storeOf(workKey string) string {
	if m := requestKey.FindStringSubmatch(workKey); m != nil {
		return m[1]
	}
	return ""
}

const storesNoLink = "s=" + Stores + "\n" +
	"if [ -L \"$s\" ]; then echo \"$s is a symlink\" >&2; exit 1; fi\n"

// StoreIn is `sh -c StoreIn sh <key> <store>` in the keeper: a new request's
// store, linked to its repository's. It is made beside the stores, where no
// request reaches, and moved to its place whole: one that is cut off never
// writes where the request already works, and StoresUnused deletes it. pnpm's index is copied, since pnpm
// writes it, and first: files that are missing pnpm fetches.
//
// The files stay the step user's and writable: Linux lets nobody link a file of
// another's that they may not write. The platform trusts its own pipeline's
// code, as with the Go cache; a file changed by accident pnpm finds by its hash.
const StoreIn = "set -e\n" + storesNoLink +
	"c=" + Root + "/$1/cache\n" +
	"n=$s/.in.$1.$$\n" +
	"s=$s/$2\n" +
	"if [ ! -d \"$s\" ] || [ -L \"$s\" ] || [ -e \"$c\" ] || [ -L \"$c\" ]; then exit 0; fi\n" +
	"umask 0\n" +
	"mkdir \"$n\" \"$n/pnpm\"\n" +
	"for v in \"$s\"/v*; do\n" +
	"  if [ ! -d \"$v/files\" ] || [ -L \"$v\" ]; then continue; fi\n" +
	"  t=$n/pnpm/${v##*/}\n" +
	"  mkdir \"$t\"\n" +
	"  for f in \"$v\"/*; do\n" +
	"    if [ -f \"$f\" ] && [ ! -L \"$f\" ]; then cp -a \"$f\" \"$t/\"; fi\n" +
	"  done\n" +
	"  cp -al \"$v/files\" \"$t/\"\n" +
	"done\n" +
	"mv -- \"$n\" \"$c\"\n" +
	"echo linked\n"

// StoreOut is `sh -c StoreOut sh <entry> <store>` in the keeper, before Remove:
// the store of a purged request becomes its repository's. Only of one that
// installed packages: a file it used has a link in node_modules too, beside
// those in its own store and in the repository's. What has no other link once
// the old store is gone was not used, and goes.
const StoreOut = "set -e\n" + storesNoLink +
	"c=" + Purged + "/$1/cache\n" +
	"p=$c/pnpm\n" +
	"if [ ! -d \"$p\" ] || [ -L \"$c\" ] || [ -L \"$p\" ]; then exit 0; fi\n" +
	"n=+1\n" +
	"if [ -d \"$s/$2\" ]; then n=+2; fi\n" +
	"if [ -z \"$(find \"$p\" -xdev -path '*/files/*' -type f -links $n | head -n 1)\" ]; then exit 0; fi\n" +
	"umask 022\n" +
	"mkdir -p \"$s\"\n" +
	"rm -rf -- \"$s\"/.old\n" +
	"if [ -e \"$s/$2\" ] || [ -L \"$s/$2\" ]; then mv -- \"$s/$2\" \"$s/.old\"; fi\n" +
	"mv -- \"$p\" \"$s/$2\"\n" +
	"rm -rf -- \"$s/.old\"\n" +
	"find \"$s/$2\" -xdev -path '*/files/*' -type f -links 1 -exec rm -f -- {} +\n" +
	"touch \"$s/$2\"\n" +
	"echo kept\n"

// StoresUnused is `sh -c StoresUnused sh <minutes>` in the keeper: the stores
// no request handed on for that long, gone, each named.
const StoresUnused = storesNoLink +
	"if [ -d \"$s\" ]; then find \"$s\" -xdev -mindepth 1 -maxdepth 1 -mmin \"+$1\" -print -exec rm -rf -- {} +; fi\n"

// storeIn runs StoreIn for a directory just made, under the key's lock.
func (w *ReleaseWork) storeIn(ctx context.Context, image, workKey string, deadline time.Duration) {
	w.store(ctx, image, StoreIn, workKey, workKey, deadline)
}

// storeOut runs StoreOut for an entry of Purged, on Sweep's lane.
func (w *ReleaseWork) storeOut(ctx context.Context, image, workKey, entry string, deadline time.Duration) {
	w.store(ctx, image, StoreOut, workKey, entry, deadline)
}

func (w *ReleaseWork) store(ctx context.Context, image, script, workKey, at string, deadline time.Duration) {
	store := storeOf(workKey)
	if store == "" {
		return
	}
	about := Stores + "/" + store
	if r := w.inKeeper(ctx, image, script, deadline, at, store); !r.OK() {
		w.warnOnce(about, "system-runner could not hand on the pnpm store "+about+": "+names.Brief(r.Detail()))
		return
	}
	w.settled(about)
}

// SweepStores deletes the stores nobody used for StoreUnused. Called at every
// estate, on Sweep's lane; it looks once per goSweepEvery.
func (w *ReleaseWork) SweepStores(ctx context.Context, deadline time.Duration) {
	now, image := w.now(), w.ownImage()
	if image == "" || !w.storesSwept.IsZero() && now.Sub(w.storesSwept) < goSweepEvery {
		return
	}
	there, err := Exists(ctx, w.docker, w.Volume(), deadline)
	if err != nil {
		return // asked again at the next estate
	}
	if there {
		r := w.inKeeper(ctx, image, StoresUnused, deadline, strconv.Itoa(int(StoreUnused.Minutes())))
		if !r.OK() {
			w.warnOnce(Stores, "system-runner could not delete the unused pnpm stores: "+names.Brief(r.Detail()))
			return
		}
	}
	w.settled(Stores)
	w.storesSwept = now
}
