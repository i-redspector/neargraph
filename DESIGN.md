# Design

## Overview

    Upsert ──> log, synced ──> graph and columns in memory ──> visible
                                         │
                                         └──> checkpoint, now and then

| Package | Content |
|---|---|
| `.` | collections, filters, log and checkpoints together |
| `internal/vec` | distances, in assembly |
| `internal/grid` | tables that grow while others read them |
| `internal/graph` | the HNSW graph |
| `internal/wal` | the log |
| `internal/vfs` | files, and the file system for tests that loses power |
| `internal/server` | HTTP |
| `cmd/neargraph` | the program |

Good places to start reading are `Collection.write` and `Collection.checkpoint`
in `collection.go`, and `Graph.walk` in `internal/graph/graph.go`.

## The graph

Comparing a query with a million vectors takes about 40 ms. In a graph where each
vector has links to others near it, a search can walk towards the query and
compare it with about a thousand. The price is that it may miss some.

HNSW ([paper](https://arxiv.org/abs/1603.09320)) puts one of 16 nodes also in a
second layer, one of 256 in a third, and so on. The search begins at the top,
where links are long.

The most important part is which links a node gets. The 16 nearest would all lie
in the same direction if there is a cluster. So a candidate is skipped if it is
nearer to a neighbour that was already chosen than to the node itself (`choose`).
What is left points in different directions.

### Readers take no locks

Locking each node on the way would cost more than reading its links. Instead
links are read and written with atomic operations. While a list is changed, a
reader can see some old and some new entries. That is harmless, since each entry
leads to a node that exists. The order of the steps makes it so:

1. The vector is stored before any link leads to the node.
2. A new node gets its own links in all layers before others link to it.
   Otherwise a search could arrive there and find no way on.
3. The entry changes last.

Rows never move (`internal/grid`). A table grows by another chunk, so a slice that
a reader holds stays valid.

### Deleting

If deleted nodes were just taken out, their neighbours would lose links, and
searches would miss more each time. FreshDiskANN
([paper](https://arxiv.org/abs/2105.09613)) shows that and has a remedy: deleted
nodes stay as stepping stones that are never returned. From time to time they are
removed all at once, and each node that loses a neighbour chooses new ones among
the neighbours of that neighbour (`Without`).

The paper uses a factor alpha that keeps some more links than the rule above. 1.0,
1.1, 1.2 and 1.4 were compared in 20 rounds that each replaced a quarter of 20000
points. With 1.1 the searches compare as many vectors and find as much as in a
new graph. With 1.0 the graph gets thinner.

Choosing links can also drop the last one that leads to a node. In a checkpoint, a
walk over all links finds these nodes, and each gets a link from a near node with
room for it.

## Distances

A search spends most of its time waiting for memory, because each vector it looks
at is somewhere else. So there is one function that compares the query with four
vectors at once. The processor then waits for all of them together, and the next
four are already requested (`Prefetch`).

Rows are filled up with zeros to a multiple of 16 elements. They add nothing to
the distance, and the assembly needs no special case for the rest.

For cosine, vectors are stored with length 1. Then |a-b|² = 2 - 2 cos(a, b), so the
Euclidean distance gives the same order, and one function is enough for both.
The rule for choosing links also relies on a real distance. The inner product is
none: a vector is not even the nearest one to itself.

## Filters

There are two simple ways, and each is bad half of the time:

- Search the graph and skip what doesn't match. If one of 1000 matches, the search
  has to look at a large part of all points.
- Find what matches and compare all of it. If half of a million match, that takes
  20 ms.

So the filter is evaluated first, into a set of bits, and then it is known how
many points match. The columns make that cheap. Strings have a list of points for
each value. Numbers are in an array, and with AVX2 a million of them take less
than 0.4 ms.

With m of n points matching, the graph has to look at about ef·n/m points, and the
scan at m. They cost the same at m = sqrt(c·ef·n). Measurements with 100000 and
1000000 points put c near 24.

That goes wrong if the points that match are all far from the query. The search
in the graph would then wander around for long. So it gives up when it has
compared as many vectors as the scan would, and the scan takes over.

## Writing

One goroutine makes all changes of a collection. It takes all requests that are
waiting, writes them to the log as one entry, syncs once, and puts them into the
graph, which uses all processors. While it does that, the next requests gather.
So with many clients there is less than one sync for each change, and nobody has
to think about two changes of the same point at the same time.

A changed point gets a new slot, and the old one is marked with the number of the
batch that ended it. A search remembers the batch at its beginning and ignores
what is newer, and still returns what died later. Without that, a point that is
being replaced could show up twice or not at all.

### The log

Each entry has a sequence number and a checksum. The interesting question is what
an entry with a wrong checksum means:

- The power failed while it was written. Then nobody was told that it is there,
  and dropping it is right.
- The disk has damaged it later. Then dropping it, and all that follows, loses
  data that was confirmed.

An entry is only written after the one before is synced. So if there is a good
entry behind the bad one, it was the disk, and the database refuses to open. To
find such an entry, the reader looks for four bytes 0xff, which can't occur in the
content: not in UTF-8, and not in the floats that are allowed.

If the last entry is damaged later, that looks like the first case. No log can
tell these apart.

After an error from `fsync`, the collection accepts no changes until it is opened
again. Linux may drop the data after an error, and the next `fsync` would report
success.

### Checkpoints

The log can't grow forever, and building the graph from it takes long. So now and
then everything is written to one file, with the arrays as they are in memory.
Opening it means to map it with `mmap`, compare the checksums and point into it.
A million vectors take 0.2 s. The mapping is private: changed pages are copied
and the file stays as it is.

A checkpoint works like a restart that nobody notices:

1. The writer begins a new log and goes on.
2. In the background, the state before that is written to a file, without the
   deleted points.
3. The file is opened and checked, and the changes from the new log are applied.
4. The writer stops for a moment, the last changes are applied, and the new index
   takes the place of the old one.
5. The old files are deleted.

The other way would be to go on with the old index in memory. But this one gets
rid of deleted points and gives memory back, and the code that is needed after a
crash runs all the time.

The names of the files say what belongs together: `checkpoint-00000007` contains
all before `log-00000007`. The highest checkpoint counts. A new one is written
under another name and renamed after it is synced, so there is no file that says
which one is current.

A checkpoint is due after as many changes as a quarter of the points, but at least
10000. All checkpoints on the way to n points then write about 5n points
altogether.

## Testing

`internal/vfs/crash.go` is a file system in memory with the rules that POSIX has,
which are looser than what most file systems do. Until a file is synced, any of
its sectors may be missing after a crash, and until its directory is synced, any
of the new names, renames and deletions. `TestCrash` cuts the power after a
random number of calls and compares the result with what was confirmed.

To see whether the tests notice mistakes, one thing at a time was taken out: each
sync of a file or directory, the truncation of an incomplete entry, the checksums,
the search for a good entry behind a bad one, the lock around the exchange of the
index, the last catching up in a checkpoint, and the rules for what a search may
see. Each time a test failed. One sync turned out to be superfluous and is gone.

Bugs that the tests found:

- A change that failed because the disk was full could appear after the next
  checkpoint, because it was in the log.
- If creating a collection failed in the last step, a crash while cleaning up
  could leave a directory with only some of its files, and the database didn't
  open any more.
- A checkpoint without the section for a field led to a panic.

## What could come next

- Vectors with 8 bits for each element for the walk, and the full ones only to
  sort the result. That needs a quarter of the memory.
- Scans on several processors.
- Checkpoints that write only what has changed.
