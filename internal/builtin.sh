#!/bin/sh
# builtin.sh generates the views of the built-in packages into internal/<name>, those of laze:html
# into lazehtml, and those of laze:guest into lazeguest, with templates/go, from the schemas of the
# release in .laze. It also generates the offsets of laze:schema and laze:layout into offsets, with
# offsets/templates. It runs that release's laze, since cmd/laze builds only once they are current. Run
# it from internal.
set -e
r=../.laze
i=laze.build/laze
gen() {
	out=$1 path=$2
	shift 2
	$r/bin/laze gen \
		-t ../templates/go -D importPath="$path" -L laze:schema=$i/internal/schema \
		-L laze:layout=$i/internal/layout -L laze:program=$i/internal/program \
		-L laze:html=$i/lazehtml -L laze:guest=$i/lazeguest \
		-o "$out" "$1"
}
for f in spec/schema spec/layout spec/program generator lib; do
	gen . $i/internal $r/$f.json
done
gen .. $i $r/spec/html.json
gen .. $i $r/spec/info.json
for f in schema layout; do
	$r/bin/laze gen -t offsets/templates -o . $r/spec/$f.json
done
gofmt -w schema layout program generator lib offsets ../lazehtml ../lazeguest/lazeguest.go
