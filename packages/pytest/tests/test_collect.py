"""A shard imports only the test files that hold its tests (`$LOCALCI_LISTING_FILE` says which those are)."""
import pytest

from conftest import run_pytest, write_project
from test_ids import list_ids


def module(name: str, body: str = "def test_a():\n    pass\n") -> str:
    """A test module that leaves `<name>.imported` behind when it is imported."""
    return "from pathlib import Path\nimport pytest\nPath(__file__).with_name('%s.imported').write_text('x')\n\n%s" % (name, body)


MINE = """
class TestCart:
    def test_pays(self):
        pass

    @pytest.mark.parametrize("qty", [1, 2])
    def test_prices(self, qty):
        pass

def test_left_out():
    pass
"""

FILES = {
    "api/test_cart.py": module("test_cart", MINE),
    "api/test_orders.py": module("test_orders"),
    "web/conftest.py": "from pathlib import Path\nPath(__file__).with_name('conftest.imported').write_text('x')\n",
    "web/test_pages.py": module("test_pages"),
}
PICK = ["TestCart › test_pays", "TestCart › test_prices[2]"]


def imported(project):
    return sorted(p.stem for p in project.rglob("*.imported"))


def forget_imports(project):
    for p in project.rglob("*.imported"):
        p.unlink()


def shard(tmp_path, extra_ids=()):
    """The project, and the environment of a shard that runs PICK, after the run's own `list`."""
    project = write_project(tmp_path / "acme-shop", FILES)
    r, tests = list_ids(project)
    listing = tmp_path / "list.log"
    # as the core leaves it: whatever else the command printed is in there too
    listing.write_text("collecting {acme}\n{not json\n" + r.stdout, encoding="utf-8")
    ids = tmp_path / "ids.txt"
    ids.write_text("\n".join([t["test"] for t in tests if t["title"] in PICK] + list(extra_ids)) + "\n")
    forget_imports(project)
    return project, {"LOCALCI_TESTS": str(ids), "LOCALCI_LISTING_FILE": str(listing)}


def began(run):
    return [e["title"] for e in run.events if e["t"] == "test.begin"]


def test_only_the_files_of_the_listed_tests_are_imported(tmp_path):
    project, env = shard(tmp_path)
    run = run_pytest(project, env=env)
    assert run.status == 0
    assert imported(project) == ["conftest", "test_cart"]  # a conftest loads even where no test file is wanted
    assert began(run) == PICK
    assert run.events[0]["total"] == 2
    assert "collecting every test file" not in run.out


def test_collect_all_imports_every_test_file(tmp_path):
    project, env = shard(tmp_path)
    run = run_pytest(project, env={**env, "LOCALCI_PYTEST_COLLECT": "all"})
    assert imported(project) == ["conftest", "test_cart", "test_orders", "test_pages"]
    assert began(run) == PICK


@pytest.mark.parametrize(
    "extra_ids,change,args",
    [
        (["ffffffffffffffff"], {}, []),
        ([], {"LOCALCI_LISTING_FILE": None}, []),  # a worker machine has no listing
        (["ffffffffffffffff"], {}, ["-n", "2"]),  # xdist: every worker collects, the line is still said once
    ],
    ids=["id-not-listed", "no-listing", "id-not-listed-xdist"],
)
def test_an_id_that_maps_to_no_file_collects_the_whole_tree_and_says_so_once(tmp_path, extra_ids, change, args):
    if args:
        pytest.importorskip("xdist")
    project, env = shard(tmp_path, extra_ids)
    run = run_pytest(project, *args, env={**env, **change})
    assert run.status == 0
    assert imported(project) == ["conftest", "test_cart", "test_orders", "test_pages"]
    assert sorted(began(run)) == PICK
    assert run.out.count("collecting every test file") == 1
