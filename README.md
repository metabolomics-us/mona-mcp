# mona-mcp

MCP server for MassBank of North America (MoNA) spectral library search and retrieval.

## Overview

This MCP server provides read-only access to the MoNA spectral database (~3.6M spectra) via the public REST API at `mona.fiehnlab.ucdavis.edu`. No authentication required.

## Tools

- `mona_search_spectra` - Search spectra by compound name, InChIKey, or metadata (Spring-filter query syntax)
- `mona_get_spectrum` - Get full spectrum details by MoNA ID
- `mona_search_count` - Count results for a query
- `mona_list_spectra` - Paginated list of all spectra
- `mona_service_info` - Server status and database statistics

## Query Syntax

MoNA uses Spring-filter syntax (not RSQL):
- `compound.names.name:'caffeine'`
- `exists(metaData.name:'ionization mode' and metaData.value:'positive')`
- `inchiKey:'RYYVLZVUVIJVGH-UHFFFAOYSA-N'`

## Installation

```bash
go install github.com/metabolomics-us/mona-mcp@latest
```

## Usage

```bash
mona-mcp serve --port 8080
```

## Development

```bash
make test
make lint
make build
```

## Deployment

Deployed at `https://mona-mcp.mcp.metabolomics.us/mcp` (no authentication required).

## License

MIT