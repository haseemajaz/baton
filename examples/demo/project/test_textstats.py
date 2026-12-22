import unittest

from textstats import stats


class StatsTest(unittest.TestCase):
    def test_counts(self):
        lines, words, freq = stats("The cat\nthe dog\n")
        self.assertEqual((lines, words), (2, 4))
        self.assertEqual(freq["the"], 2)

    def test_empty(self):
        self.assertEqual(stats("")[:2], (0, 0))


if __name__ == "__main__":
    unittest.main()
