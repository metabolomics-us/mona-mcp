#!/bin/bash
#SBATCH --job-name=mona-mcp
#SBATCH --partition=production
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --cpus-per-task=2
#SBATCH --mem=1G
#SBATCH --time=30-00:00:00
#SBATCH --output=/var/log/mona-mcp/slurm-%j.out
#SBATCH --error=/var/log/mona-mcp/slurm-%j.err

# mona-mcp SLURM job for whiteale.fiehnlab.ucdavis.edu
# Service: mona.mcp.metabolomics.us (reverse proxied)

set -euo pipefail

echo "Starting mona-mcp server at $(date)"
echo "Job ID: $SLURM_JOB_ID"
echo "Node: $HOSTNAME"
echo "CPUs: $SLURM_CPUS_PER_TASK"
echo "Memory: $SLURM_MEM_PER_NODE"

# Environment
export PORT=8080
export VERSION="1.0.0"

# Binary location (deployed by ops team)
MONA_MCP_BIN="/opt/mona-mcp/mona-mcp"

if [ ! -x "$MONA_MCP_BIN" ]; then
    echo "ERROR: mona-mcp binary not found or not executable at $MONA_MCP_BIN"
    exit 1
fi

echo "Starting mona-mcp on port $PORT"
exec "$MONA_MCP_BIN"