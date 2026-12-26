# neargraph

A vector database in Go. It stores vectors with ids and JSON data, and finds the
ones that are nearest to a given vector. That is the part of semantic search and
RAG that comes after a model has turned texts or images into vectors.

You can use it as a package in your program, like SQLite, or run it as a server.
The index, the log and the file format are made from scratch, and the only
dependency is `golang.org/x/sys`. The point is to see how such a database works.
For real data, take one that more people have tested.

## Try it

You need Go 1.26 or newer, and Linux or macOS.

    go build ./cmd/neargraph
    ./neargraph serve

Then, in another terminal:

    curl -X PUT localhost:7700/collections/fruit -H 'Content-Type: application/json' -d '
      {"dim": 3, "fields": {"color": "string", "grams": "number"}}'

    curl localhost:7700/collections/fruit/points -H 'Content-Type: application/json' -d '{"points": [
      {"id": "apple",  "vector": [0.9, 0.1, 0.3], "data": {"color": "red", "grams": 180}},
      {"id": "cherry", "vector": [0.8, 0.0, 0.9], "data": {"color": "red", "grams": 8}},
      {"id": "banana", "vector": [0.1, 0.9, 0.2], "data": {"color": "yellow", "grams": 120}}]}'

    curl localhost:7700/collections/fruit/search -H 'Content-Type: application/json' -d '
      {"vector": [1, 0, 0.4], "k": 2, "filter": {"grams": {"lt": 150}}}'

In Go:

```go
db, err := neargraph.Open("data", nil)
docs, err := db.Create("docs", neargraph.Config{Dim: 384})
err = docs.Upsert(neargraph.Point{ID: "a", Vector: v, Data: []byte(`{"title": "A"}`)})
hits, err := docs.Search(neargraph.Query{Vector: q, K: 5})
```

[example_test.go](example_test.go) is a complete program.

## What it does

- Approximate search with an HNSW graph, or exact search if you ask for it.
  Cosine and Euclidean distance.
- Filters on strings, lists of strings, numbers and bools. Depending on how many
  points match, a search goes through the graph or compares all of them. The
  answer says which.
- When a call to add or delete points returns, the change is on the disk. After a
  crash, either all points of a call are there or none.
- A search sees the points as they were when it began, also while others are
  changing them.
- Damaged files are noticed when the database is opened.
- Deleted points leave the graph in the background, and it stays as good as a
  new one.

| Request | |
|---|---|
| `GET /collections` | list with settings and numbers |
| `PUT /collections/{name}` | create: `dim`, `metric` (`cosine` or `l2`), `fields`, `m`, `ef_construction` |
| `GET`, `DELETE /collections/{name}` | |
| `POST /collections/{name}/points` | add or replace: `points` |
| `GET`, `DELETE /collections/{name}/points/{id}` | |
| `POST /collections/{name}/delete` | `ids` |
| `POST /collections/{name}/search` | `vector`, `k`, `ef`, `filter`, `exact` |

Conditions of a filter are a value, or `in`, `not`, `gt`, `gte`, `lt` and `lte`.
All of them must be met.

## What it doesn't

- There are no users, no passwords and no TLS. The server listens on 127.0.0.1
  unless you tell it otherwise.
- One process on one machine, no replication.
- The vectors take 4 bytes for each element and should fit in memory. There is no
  quantization.
- A checkpoint writes the whole collection again, each time it has grown by a
  quarter. It needs the space on the disk twice for a moment.
- Changes since the last checkpoint are put into the graph again at the start,
  which takes as long as the first time.
- The inner product is no metric here. For vectors of length 1, cosine gives the
  same order.
- You choose the fields for filters when you create a collection.

## Tests

    go test ./...

- A file system in memory loses power at random moments and forgets any of the
  sectors, file names and deletions that were not synced. After that, the
  database must have all confirmed changes. One run has about 1700 such crashes.
- Each byte of a small database is damaged, one at a time.
- A process that is writing is killed with `kill -9`.
- Random changes, filters, checkpoints and restarts are compared with a map.
- A quarter of the points is replaced again and again. Afterwards, searches find
  as many of the nearest points as in a graph that is built at once.
- `go test -fuzz FuzzCheckpoint .` damages checkpoints and repairs the checksums.

They pass on Linux with x86-64 and arm64 and on macOS with arm64.

## Speed

Searches for the 10 nearest of a million vectors. Recall is the share of them that
a search finds. With `ef` you choose between fast and thorough.

[SIFT1M](http://corpus-texmex.irisa.fr/) has 1,000,000 vectors with 128 elements
that describe parts of real images. On a GitHub Actions machine with 4 processors:

| | recall | searches/s, 1 thread | searches/s, 4 threads | median |
|---|---|---|---|---|
| ef 32 | 89.4 % | 11400 | 31000 | 0.09 ms |
| ef 64, the default | 95.9 % | 6500 | 17900 | 0.16 ms |
| ef 128 | 98.9 % | 3600 | 10000 | 0.28 ms |
| ef 256 | 99.8 % | 1900 | 5700 | 0.53 ms |

Adding them in batches of 1000, each one synced, takes 181 s there.

The other numbers are from a virtual machine with 4 processors (Xeon, 2.1 GHz) and
1,000,000 made-up vectors with 128 elements in 256 clusters. These are easier to
find.

| | recall | searches/s, 1 thread | searches/s, 4 threads | median |
|---|---|---|---|---|
| ef 16 | 86.6 % | 23100 | 107300 | 0.04 ms |
| ef 32 | 96.1 % | 15300 | 66300 | 0.06 ms |
| ef 64, the default | 99.3 % | 6500 | 35100 | 0.13 ms |
| ef 128 | 99.9 % | 4900 | 20200 | 0.20 ms |
| filter, 50 % match | 99.7 % | 1700 | 6500 | 0.56 ms |
| filter, 5 % match | 100.0 % | 650 | 2600 | 1.48 ms |
| filter, 1 % match | 100 % | 1500 | 5500 | 0.65 ms |

Adding them takes 87 s. The files have
697 MB, and opening them takes 0.2 s.

For comparison, hnswlib 0.8.0 with the same vectors and the same M and
ef_construction:

| | recall | searches/s, 1 thread | searches/s, 4 threads |
|---|---|---|---|
| ef 16 | 86.6 % | 19800 | 85300 |
| ef 32 | 96.2 % | 12700 | 53200 |
| ef 64 | 99.3 % | 7100 | 29300 |
| ef 128 | 99.9 % | 4300 | 17200 |

It builds the graph in 69 s, in memory only. It was called from Python with all
queries at once.

`neargraph bench -n 1000000` does the measurements, and with `-base`, `-query`
and `-truth` it takes data sets like SIFT1M, as in
[sift.yml](.github/workflows/sift.yml).

[DESIGN.md](DESIGN.md) explains how it works and why.

## License

MIT
