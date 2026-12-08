import math
import os
import sys
import unittest

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import dp_mechanism as dp  # noqa: E402


def config(**overrides):
    values = dict(epsilon=4.0, delta=1e-5, clip_norm=2.0, total_rounds=10)
    values.update(overrides)
    return dp.DPConfig(**values)


def embeddings(rows):
    return np.asarray(rows, dtype=np.float32)


class CalibrationTest(unittest.TestCase):
    def test_rho_and_epsilon_round_trip(self):
        for epsilon in (0.1, 1.0, 8.0, 100.0):
            rho = dp.epsilon_to_rho(epsilon, 1e-5)
            self.assertAlmostEqual(dp.rho_to_epsilon(rho, 1e-5), epsilon, places=9)

    def test_sigma_matches_per_round_rho(self):
        cfg = config()
        rho = cfg.sensitivity ** 2 / (2 * cfg.sigma ** 2)
        self.assertAlmostEqual(rho, cfg.rho_round, places=12)

    def test_more_rounds_need_more_noise(self):
        self.assertGreater(config(total_rounds=40).sigma, config(total_rounds=10).sigma)

    def test_full_budget_spends_exactly_the_target_epsilon(self):
        cfg = config()
        accountant = dp.PrivacyAccountant(cfg)
        for _ in range(cfg.total_rounds):
            accountant.ensure_budget()
            accountant.record_release()
        self.assertAlmostEqual(accountant.epsilon_spent, cfg.epsilon, places=9)

    def test_budget_is_exhausted_after_the_planned_rounds(self):
        cfg = config(total_rounds=2)
        accountant = dp.PrivacyAccountant(cfg)
        for _ in range(2):
            accountant.ensure_budget()
            accountant.record_release()
        with self.assertRaises(dp.BudgetExhausted):
            accountant.ensure_budget()

    def test_invalid_parameters_are_rejected(self):
        for bad in (dict(epsilon=0), dict(epsilon=-1), dict(epsilon=float("inf")),
                    dict(delta=0), dict(delta=1), dict(clip_norm=0),
                    dict(total_rounds=0), dict(total_rounds=2.5), dict(epsilon=True)):
            with self.assertRaises(dp.DPError, msg=str(bad)):
                config(**bad)


class PrivatiseTest(unittest.TestCase):
    def test_clip_rows_bounds_norms_and_keeps_small_rows(self):
        rows = np.array([[3.0, 4.0], [0.3, 0.4]])
        clipped = dp.clip_rows(rows, 1.0)
        np.testing.assert_allclose(np.linalg.norm(clipped, axis=1), [1.0, 0.5])
        np.testing.assert_allclose(clipped[1], rows[1])

    def test_noise_has_the_calibrated_standard_deviation(self):
        cfg = config()
        rng = np.random.default_rng(0)
        zeros = dp.serialise_array(embeddings(np.zeros((50000, 4))))
        noised = dp.deserialise_array(dp.privatise_embeddings(zeros, cfg, rng))
        self.assertAlmostEqual(float(noised.std()), cfg.sigma, delta=0.02 * cfg.sigma)
        self.assertAlmostEqual(float(noised.mean()), 0.0, delta=0.02 * cfg.sigma)

    def test_shape_and_dtype_are_preserved(self):
        rows = embeddings(np.arange(12).reshape(3, 4))
        result = dp.deserialise_array(
            dp.privatise_embeddings(dp.serialise_array(rows), config(), np.random.default_rng(1)))
        self.assertEqual(result.shape, rows.shape)
        self.assertEqual(result.dtype, np.float32)

    def test_unseeded_releases_differ(self):
        payload = dp.serialise_array(embeddings([[1.0, 2.0, 3.0, 4.0]]))
        first = dp.privatise_embeddings(payload, config(), np.random.default_rng())
        second = dp.privatise_embeddings(payload, config(), np.random.default_rng())
        self.assertNotEqual(first, second)

    def test_non_finite_values_are_rejected(self):
        payload = dp.serialise_array(embeddings([[1.0, float("nan")]]))
        with self.assertRaises(dp.DPError):
            dp.privatise_embeddings(payload, config(), np.random.default_rng())

    def test_non_float_and_malformed_input_are_rejected(self):
        with self.assertRaises(dp.DPError):
            dp.privatise_embeddings(dp.serialise_array(np.ones((2, 2), dtype=np.int64)),
                                    config(), np.random.default_rng())
        with self.assertRaises(dp.DPError):
            dp.privatise_embeddings("not json", config(), np.random.default_rng())

    def test_wire_format_matches_the_vfl_services(self):
        rows = embeddings([[1.5, -2.5]])
        encoded = dp.serialise_array(rows)
        # vfl-train/vfl-train-model use [dtype, latin1 bytes, shape]
        import json
        dtype, raw, shape = json.loads(encoded)
        self.assertEqual((dtype, shape), ("float32", [1, 2]))
        self.assertEqual(np.frombuffer(raw.encode("latin1"), np.float32).tolist(), [1.5, -2.5])


if __name__ == "__main__":
    unittest.main()
