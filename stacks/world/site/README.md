# {{.Repo}}

The showcase site of the world {{.Title}}: its map, its places and their stories, the film of a flight
through it and its highlight reels, to share and to keep even once the server is gone.

The [world showcase factory](https://github.com/save-the-world-org/world-showcase) builds it from the
world, with jobs asked for on the world server's admin page (its Showcase section), and opens a pull
request here for each build. `world.json` is the factory's input; `main.go` is the site's server, which
serves the site from itself and the films and the map from its volume, fetching what `media.json` lists.

Installed by [worldkeep](https://github.com/save-the-world-org/worldkeep) from the world stack.
