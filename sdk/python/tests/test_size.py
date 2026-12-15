"""create_sandbox size: vCPUs and memory sent at creation and read back."""

SANDBOX = {"id": "sbx_1", "tenant_id": "tenant-a", "state": "running"}


def test_create_sandbox_sends_the_size_and_maps_it_back(api):
    api.answer(201, {**SANDBOX, "cpu_count": 2, "memory_mb": 1024})

    sandbox = api.client.create_sandbox(cpu_count=2, memory_mb=1024)

    assert api.last.json == {"cpu_count": 2, "memory_mb": 1024}
    assert (sandbox.info.cpu_count, sandbox.info.memory_mb) == (2, 1024)


def test_a_sandbox_without_a_size_sends_none_and_reads_zero(api):
    api.answer(201, SANDBOX)

    sandbox = api.client.create_sandbox()

    assert "cpu_count" not in api.last.json and "memory_mb" not in api.last.json
    assert (sandbox.info.cpu_count, sandbox.info.memory_mb) == (0, 0)
