# go-invoice-checker-updater

Go library that reads the signed directory of e-invoice checks published by
[invoice-checker-updates](https://github.com/tim-riep/invoice-checker-updates),
or by another repository of the same form.

    go get github.com/tim-riep/go-invoice-checker-updater

The library finds, verifies and caches. The application decides and stores:

| Library | Application |
|---|---|
| finds releases, checks signature, chain, revocation and schema | confirms a new major |
| names the licence of a download and fetches its text | accepts or refuses it |
| downloads, compares hashes, unpacks, looks into the cache first | keeps the data behind `Store` |
| selects the checks for a document | runs them |

It writes no files. [example_test.go](example_test.go) shows a whole run.

## Set up

```go
u, err := updater.New(updater.Config{Store: store, Engine: "1.3"})
```

`Engine` is the version of the application, compared with `minEngine`. `Store`
has two methods, `Load` and `Save`. Its documentation lists the keys, which can
be used as relative paths. Whoever can write to the store can also write
consents; releases, revocation lists and files are verified again whenever they
are read.

Every instance can read another public repository on GitHub. It then needs the
root certificate its releases are signed under:

```go
root, err := updater.ParseCertificate(pem)
u, err := updater.New(updater.Config{Store: store, Engine: "1.3", Repository: "owner/name", Root: root})
```

Instances may share a store: they then share files and consents, but each
repository has its own release.

## Updates

`Update` changes to the newest release of the major in use. A new major, the
first one included, is only offered as `Status.NewMajor`, with the checks that
are new. `Confirm` changes to it. Lower numbers and lower majors are never
accepted.

`Release` returns the release in use without any request. Show its `Warnings` in
the result of a check: the major is no longer maintained, or a revocation list
is missing or out of date.

## Applications and checks

An application is a kind of document, so far only `invoice`. `Release` lists
them, and every syntax and check names its own. In releases of the formats 1 and
2, which do not have applications, everything belongs to `invoice`.

`Release.SyntaxOf` recognises a document by its root element and so tells its
application and syntax. `Release.Select` chooses the checks of an application
for the syntax, identifier and date of a document; for invoices these are BT-24
and the day of receipt. With a `Country` it adds the checks that apply to every
document there, unless a chosen check requires them already. `Release.Expand`
lists what all of them require, without a request. If `Select` returns no items,
the document has not been checked, and the result must say so.

Since format 4, `Syntax.DocumentIdentifier` says where a document has its
identifier, and `Release.Countries` lists the checks of a country by usage. The
application knows the country; it is not taken from the document.

## Licences

Nothing is downloaded before the application has accepted its licence:

1. `Fetch(ctx, items)` returns what is in the store. If something is missing, it
   returns a `*LicenseRequiredError` with the links to the licences instead.
   Nothing has been requested yet.
2. `LicenseText` downloads a licence and returns it with its hash.
3. `Fetch(ctx, items, answers...)` with an answer to each text downloads the
   rest: `text.Answer(updater.AcceptOnce)`, `AcceptAlways` or `Deny`.

Steps can be hours apart or in different processes; licences and answers can be
stored as JSON. Before the download the library reads the licence again. If its
text is not the one that was accepted, it asks again.

`AcceptOnce` is for one call of `Fetch`. The files stay in the store and can be
used from there without another question. `AcceptAlways` is remembered for the
hash of the text and its place, which is the link **without the commit** in it.
So new versions of the rules do not ask again while the repository keeps its
licence, and any change of the text does. `ForgetLicense` takes it back.

Some links lead to a web page or a schema with the licence in a comment; look at
`LicenseText.ContentType` before you show it.

## Limits

- An application on an older major uses the API of GitHub to find its newest
  release, which allows 60 requests per hour and address without an account.
- `schema/` holds copies of the schemas of invoice-checker-updates. A release
  with a newer `schemaVersion` is refused, with a warning, and the major in use
  goes on. The library then needs an update.

## Tests

`go test ./...` needs no network. `UPDATER_LIVE=1 go test -run Live -v .` goes
through a whole run with the real repository.

## License

Apache-2.0. The checks themselves come under the licences of their publishers.
