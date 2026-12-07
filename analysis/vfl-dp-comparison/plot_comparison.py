"""Plot accuracy per round and time per round for the baseline and DP runs in this folder."""
import json
from itertools import accumulate
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt

HERE = Path(__file__).parent
RUNS = [
    ("Baseline (no DP)", "baseline-S1-20261207-165230.json"),
    ("DP, epsilon = 0.1", "dp-eps0.1-S8-20261207-162814.json"),
    ("DP, epsilon = 1e6", "dp-eps1e6-S8-20261207-163656.json"),
]


def load(name):
    rounds = json.loads((HERE / name).read_text())["results"]
    x = [r["train_round"] + 1 for r in rounds]
    acc = [r["accuracy"] for r in rounds]
    ms = [r["timing"]["round_ms"] for r in rounds]
    return x, acc, ms


def plot(index, ylabel, title, out, cumulative=False):
    fig, ax = plt.subplots(figsize=(9, 5))
    for label, name in RUNS:
        data = load(name)
        y = list(accumulate(data[index])) if cumulative else data[index]
        ax.plot(data[0], y, label=label, linewidth=1.5)
    ax.set_xlabel("Round")
    ax.set_ylabel(ylabel)
    ax.set_title(title)
    ax.grid(alpha=0.3)
    ax.legend()
    fig.tight_layout()
    fig.savefig(HERE / out, dpi=150)
    plt.close(fig)


if __name__ == "__main__":
    plot(1, "Accuracy (%)", "Accuracy per round (50 rounds)", "accuracy_per_round.png")
    plot(2, "Round time (ms)", "Time per round (50 rounds)", "time_per_round.png")
    plot(2, "Cumulative time (ms)", "Cumulative time per round (50 rounds)",
         "cumulative_time_per_round.png", cumulative=True)
