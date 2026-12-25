"""The Platform protocol version a managed validator reports is the one in force."""
import importlib.util
from pathlib import Path
import unittest

spec=importlib.util.spec_from_file_location('managed_worker',Path(__file__).parents[1]/'worker.py')
worker=importlib.util.module_from_spec(spec);spec.loader.exec_module(worker)

PROTX='a'*64


class Validator(worker.Worker):
    """health() with the node's three Tenderdash answers and DAPI's given."""
    def __init__(self, status):
        super().__init__(dict(fleet=dict(metadata=dict(name='fixture')),target=dict(role='validator'),referenceHeight=7))
        self.status=status
    def port(self, c, container_port):
        return 36657
    def http(self, port, method):
        return {'status':self.status,
                'validators':dict(total='1',validators=[dict(pro_tx_hash=PROTX.upper(),voting_power='100')]),
                'block?height=7':dict(block_id=dict(hash='B'*64))}[method]
    def dapi(self, selected):
        return dict(height=900,chain='dash-testnet-51',node='c'*40,protx='')


def status(sync_info, app='16'):
    return dict(node_info=dict(network='dash-testnet-51',protocol_version=dict(p2p='12',block='14',app=app)),
                sync_info=dict(dict(latest_block_height='900',catching_up=False),**sync_info),validator_info={})


class ProtocolTest(unittest.TestCase):
    def test_the_version_in_force_is_the_latest_block_headers(self):
        # Tenderdash 3.0 reports in node_info what Drive answered when
        # Tenderdash started: the newest version that Drive knows (16 here),
        # whatever the chain runs (12).
        for sync_info, expected in [
            (dict(latest_app_version='12'),12),   # Tenderdash 2.1 and later
            (dict(latest_app_version=12),12),
            (dict(latest_app_version='0'),16),    # before block one
            (dict(),16),                          # Tenderdash 2.0 and earlier
            (dict(latest_app_version=None),16),
        ]:
            self.assertEqual(worker.platform_protocol(status(sync_info)),expected,sync_info)
            chain,problems=Validator(status(sync_info)).health({'tenderdash':{}})
            self.assertEqual(problems,[],sync_info)
            self.assertEqual(chain['platformProtocol'],expected,sync_info)
            self.assertEqual((chain['platformHeight'],chain['platformHash'],chain['votingPower']),(900,'b'*64,{PROTX:100}))

    def test_an_unreadable_version_is_no_health_report(self):
        for sync_info in [dict(latest_app_version='twelve'),dict(latest_app_version={})]:
            chain,problems=Validator(status(sync_info)).health({'tenderdash':{}})
            self.assertEqual(problems,['platform-health-unavailable'],sync_info)
            self.assertNotIn('platformProtocol',chain)
        broken=status({});del broken['node_info']['protocol_version']
        chain,problems=Validator(broken).health({'tenderdash':{}})
        self.assertEqual(problems,['platform-health-unavailable'])


if __name__=='__main__':
    unittest.main()
