"""Gaussian-mechanism helpers for the vfl-dp stage.

Kept free of DYNAMOS imports so it can be unit tested on its own.

Calibration and accounting use zero-concentrated DP (zCDP). Each release of the
clipped embeddings is a Gaussian mechanism with L2 sensitivity `sensitivity`
and noise std `sigma`, which is rho = sensitivity^2 / (2 sigma^2) zCDP. zCDP
composes by adding rho over releases, and rho-zCDP implies
(rho + 2 sqrt(rho ln(1/delta)), delta)-DP (Bun & Steinke, 2016).
"""

import json
import math
from dataclasses import dataclass

import numpy as np

# Replace-one adjacency: swapping one row changes its clipped embedding by at most 2C.
SENSITIVITY_FACTOR = 2.0


class DPError(ValueError):
    """Invalid parameters or input; the stage must not release the data."""


class BudgetExhausted(DPError):
    """All planned releases have been spent."""


def serialise_array(array):
    """Same wire format as the VFL client/server services."""
    return json.dumps([
        str(array.dtype),
        array.tobytes().decode("latin1"),
        array.shape])


def deserialise_array(string):
    try:
        encoded = json.loads(string)
        data_type = np.dtype(encoded[0])
        array = np.frombuffer(encoded[1].encode("latin1"), data_type)
        if len(encoded) > 2:
            return array.reshape(encoded[2])
        return array
    except (TypeError, ValueError, IndexError, KeyError, AttributeError) as e:
        raise DPError(f"could not decode embeddings: {e}") from e


def epsilon_to_rho(epsilon, delta):
    """Largest rho whose zCDP-to-DP conversion stays within (epsilon, delta)."""
    log_term = math.log(1.0 / delta)
    root = math.sqrt(log_term + epsilon) - math.sqrt(log_term)
    return root * root


def rho_to_epsilon(rho, delta):
    return rho + 2.0 * math.sqrt(rho * math.log(1.0 / delta))


def _positive_finite(name, value):
    if not isinstance(value, (int, float)) or isinstance(value, bool) or not math.isfinite(value) or value <= 0:
        raise DPError(f"{name} must be a positive finite number, got {value!r}")


@dataclass(frozen=True)
class DPConfig:
    """Privacy target for one job: (epsilon, delta) over `total_rounds` releases."""
    epsilon: float
    delta: float
    clip_norm: float
    total_rounds: int

    def __post_init__(self):
        _positive_finite("dp_epsilon", self.epsilon)
        _positive_finite("dp_delta", self.delta)
        _positive_finite("dp_clip_norm", self.clip_norm)
        if self.delta >= 1:
            raise DPError(f"dp_delta must be below 1, got {self.delta!r}")
        if isinstance(self.total_rounds, bool) or not isinstance(self.total_rounds, int) or self.total_rounds < 1:
            raise DPError(f"dp_total_rounds must be a positive integer, got {self.total_rounds!r}")

    @property
    def rho_total(self):
        return epsilon_to_rho(self.epsilon, self.delta)

    @property
    def rho_round(self):
        return self.rho_total / self.total_rounds

    @property
    def sensitivity(self):
        return SENSITIVITY_FACTOR * self.clip_norm

    @property
    def sigma(self):
        return self.sensitivity / math.sqrt(2.0 * self.rho_round)


class PrivacyAccountant:
    """Counts releases of one job and the privacy spent so far."""

    def __init__(self, config):
        self.config = config
        self.releases = 0

    def ensure_budget(self):
        if self.releases >= self.config.total_rounds:
            raise BudgetExhausted(
                f"privacy budget exhausted after {self.releases} releases")

    def record_release(self):
        self.releases += 1

    @property
    def rho_spent(self):
        return self.releases * self.config.rho_round

    @property
    def epsilon_spent(self):
        return rho_to_epsilon(self.rho_spent, self.config.delta)

    def metadata(self):
        return {
            "dp_applied": "1",
            "dp_sigma": repr(self.config.sigma),
            "dp_releases": str(self.releases),
            "dp_rho_spent": repr(self.rho_spent),
            "dp_epsilon_spent": repr(self.epsilon_spent),
        }


def clip_rows(array, clip_norm):
    """Scale each row (first axis) so its L2 norm is at most clip_norm."""
    flat = array.reshape(array.shape[0], -1) if array.ndim > 1 else array.reshape(1, -1)
    norms = np.linalg.norm(flat, axis=1, keepdims=True)
    scale = np.minimum(1.0, clip_norm / np.maximum(norms, 1e-12))
    return (flat * scale).reshape(array.shape)


def privatise_embeddings(serialised, config, rng):
    """Clip and noise a serialised embedding matrix; returns the serialised result."""
    array = deserialise_array(serialised)
    if array.dtype.kind != "f" or array.size == 0:
        raise DPError("embeddings must be a non-empty floating-point array")
    if not np.isfinite(array).all():
        raise DPError("embeddings contain non-finite values")

    clipped = clip_rows(array.astype(np.float64), config.clip_norm)
    noised = clipped + rng.normal(0.0, config.sigma, size=clipped.shape)
    return serialise_array(noised.astype(array.dtype))
