import importlib.util,json,tempfile,time,unittest
from pathlib import Path
from unittest.mock import patch
spec=importlib.util.spec_from_file_location('worker',Path(__file__).parents[1]/'worker.py')
w=importlib.util.module_from_spec(spec);spec.loader.exec_module(w)

class MiningTest(unittest.TestCase):
 def fixture(self,root):
  worker=w.Worker(dict(fleet={'chainType':'testnet','metadata':{'name':'testnet'}},target={'name':'miner','role':'core','miningService':'dashd-generate-miner.service'},operationId='a'*64,migration={'kind':'legacy-testnet-v5','readinessDriven':True,'miners':['miner']},expected={'mining':{'serviceHash':'hash','active':True}}),root=Path(root))
  state={'active':True,'calls':[],'rpc':0,'drain':True}
  worker.owner=lambda:None;worker.mining_service=lambda:('hash',state['active'])
  worker.observe=lambda:{'mining':worker.mining_receipt()};worker.assert_baseline=lambda *a:None;worker.containers=lambda:({}, {})
  def rpc(*args):
   state['rpc']+=1
   return {'active_commands':([{'method':'generatetoaddress'}] if state['rpc']==1 else [])}
  worker.rpc=rpc
  def run(args,**kwargs):
   state['calls'].append(args)
   if args[0]=='systemd-run':
    # The watchdog is armed for a receipt that is not on record yet.
    receipt=worker.read('mining-pause.json')
    self.assertTrue(receipt is None or receipt.get('token')!=args[-1]);compile(args[args.index('-c')+1],'<recovery>','exec')
   if args[:2]==['systemctl','stop']:
    self.assertEqual('systemd-run',state['calls'][-2][0]);self.assertTrue(worker.read('mining-pause.json')['paused']);state['active']=False
   if args[:2]==['systemctl','start']:state['active']=True
   return b''
  return worker,state,run
 def test_recovery_armed_before_stop_and_server_rpc_drained(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root)
   with patch.object(w,'run',run),patch.object(w.time,'sleep'):
    self.assertTrue(worker.mining_pause()['mining']['paused'])
    self.assertEqual(2,state['rpc'])
    worker.mining_resume();self.assertTrue(state['active']);self.assertFalse(worker.read('mining-pause.json')['paused'])
 def test_foreign_lease_not_resumed(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root);state['active']=False
   worker.atomic('mining-pause.json',{'paused':True,'operationId':'b'*64,'serviceHash':'hash'})
   with patch.object(w,'run',run),self.assertRaisesRegex(w.Failure,'mining-owner-or-drift'):worker.mining_resume()
   self.assertFalse(state['calls'])
 def test_running_foreign_lease_is_neither_resumed_nor_taken_over(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root);state['active']=False
   lease={'paused':True,'operationId':'b'*64,'serviceHash':'hash','expiresAt':int(time.time())+600,'token':'t'*32}
   worker.atomic('mining-pause.json',lease)
   with patch.object(w,'run',run),self.assertRaisesRegex(w.Failure,'mining-owner-or-drift'):worker.mining_resume()
   with patch.object(w,'run',run),self.assertRaisesRegex(w.Failure,'mining-existing-pause'):worker.mining_pause()
   self.assertFalse(state['calls']);self.assertEqual(lease,worker.read('mining-pause.json'))
 def test_lapsed_pause_without_its_watchdog_does_not_refuse_every_later_operation(self):
  # The watchdog is a transient timer: a reboot removes it and leaves the
  # miner stopped, with a receipt that only its own operation could clear.
  for action in ['mining_pause','mining_resume']:
   with tempfile.TemporaryDirectory() as root:
    worker,state,run=self.fixture(root);state['active']=False
    worker.atomic('mining-pause.json',{'paused':True,'operationId':'b'*64,'serviceHash':'hash','expiresAt':int(time.time())-60,'token':'t'*32})
    with patch.object(w,'run',run),patch.object(w.time,'sleep'):result=getattr(worker,action)()
    self.assertEqual(['systemctl','start','dashd-generate-miner.service'],state['calls'][0])
    receipt=worker.read('mining-pause.json')
    if action=='mining_resume':
     # Mining is restored, as the timer would have restored it.
     self.assertTrue(state['active']);self.assertEqual(1,len(state['calls']))
     self.assertEqual(('b'*64,False,True),(receipt['operationId'],receipt['paused'],receipt['watchdogResumed']))
    else:
     # Restored first, then paused anew for this operation under a new watchdog.
     self.assertEqual(['systemctl','systemd-run','systemctl'],[c[0] for c in state['calls']])
     self.assertFalse(state['active']);self.assertTrue(result['mining']['paused'])
     self.assertEqual(('a'*64,True),(receipt['operationId'],receipt['paused']));self.assertNotEqual('t'*32,receipt['token'])
 def test_lapsed_pause_of_a_changed_unit_is_left_alone(self):
  # As the watchdog itself refuses to start a unit that is not the one paused.
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root);state['active']=False
   lease={'paused':True,'operationId':'b'*64,'serviceHash':'other-unit','expiresAt':int(time.time())-60,'token':'t'*32}
   worker.atomic('mining-pause.json',lease)
   with patch.object(w,'run',run),self.assertRaisesRegex(w.Failure,'mining-existing-pause'):worker.mining_pause()
   with patch.object(w,'run',run),self.assertRaisesRegex(w.Failure,'mining-owner-or-drift'):worker.mining_resume()
   self.assertFalse(state['calls']);self.assertEqual(lease,worker.read('mining-pause.json'))
 def test_unowned_inactive_service_not_started(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root);state['active']=False
   with patch.object(w,'run',run),self.assertRaisesRegex(w.Failure,'mining-unowned-inactive'):worker.mining_resume()
   self.assertFalse(state['calls'])
 def test_lost_stop_response_keeps_recovery_receipt(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root)
   def lost(args,**kwargs):
    result=run(args,**kwargs)
    if args[:2]==['systemctl','stop']:raise w.Failure('lost-stop')
    return result
   with patch.object(w,'run',lost),self.assertRaisesRegex(w.Failure,'lost-stop'):worker.mining_pause()
   self.assertTrue(worker.read('mining-pause.json')['paused'])
   with patch.object(w,'run',run):worker.mining_resume()
   self.assertTrue(state['active'])
 def test_failed_watchdog_arm_never_stops_generation_and_records_no_pause(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root)
   def broken(args,**kwargs):
    if args[0]=='systemd-run':raise w.Failure('arm-failed')
    return run(args,**kwargs)
   with patch.object(w,'run',broken),self.assertRaisesRegex(w.Failure,'arm-failed'):worker.mining_pause()
   self.assertTrue(state['active'])
   # Nothing was paused, so nothing says so: the next operation is not
   # refused for a pause that never happened.
   self.assertIsNone(worker.read('mining-pause.json'))
   worker.q['operationId']='b'*64
   with patch.object(w,'run',run),patch.object(w.time,'sleep'):self.assertTrue(worker.mining_pause()['mining']['paused'])
   with patch.object(w,'run',run):worker.mining_resume()
 def test_fleet_renew_arms_before_commit_and_old_timer_is_cancelled(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root);worker.q['migration']['fleetMiningPause']=True
   with patch.object(w,'run',run),patch.object(w.time,'sleep'):worker.mining_pause()
   old=worker.read('mining-pause.json');state['calls']=[]
   def renewed(args,**kwargs):
    if args[0]=='systemd-run':
     self.assertEqual(old,worker.read('mining-pause.json'))
     compile(args[args.index('-c')+1],'<recovery>','exec')
    state['calls'].append(args);return b''
   with patch.object(w,'run',renewed):worker.mining_renew()
   new=worker.read('mining-pause.json')
   self.assertNotEqual(old['token'],new['token']);self.assertFalse(state['active'])
   self.assertEqual(state['calls'][1],['systemctl','stop','dashnet-mining-'+old['token']+'.timer'])
 def test_failed_renew_keeps_old_recovery_authoritative(self):
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root);worker.q['migration']['fleetMiningPause']=True
   with patch.object(w,'run',run),patch.object(w.time,'sleep'):worker.mining_pause()
   old=worker.read('mining-pause.json')
   with patch.object(w,'run',side_effect=w.Failure('arm-failed')),self.assertRaisesRegex(w.Failure,'arm-failed'):worker.mining_renew()
   self.assertEqual(old,worker.read('mining-pause.json'))
 def test_expired_or_foreign_renew_cannot_reacquire(self):
  for change in [{'expiresAt':0},{'operationId':'b'*64},{'serviceHash':'foreign'}]:
   with tempfile.TemporaryDirectory() as root:
    worker,state,run=self.fixture(root);worker.q['migration']['fleetMiningPause']=True
    with patch.object(w,'run',run),patch.object(w.time,'sleep'):worker.mining_pause()
    marker=worker.read('mining-pause.json');marker.update(change);worker.atomic('mining-pause.json',marker)
    with patch.object(w,'run') as commands,self.assertRaisesRegex(w.Failure,'mining-lease-lost'):worker.mining_renew()
    commands.assert_not_called()
 def test_worker_dispatches_real_mining_lifecycle(self):
  # Exercise execute(), not just direct method calls: the old dispatcher
  # rejected every mining action although its methods passed unit tests.
  with tempfile.TemporaryDirectory() as root:
   worker,state,run=self.fixture(root);worker.q['migration']['fleetMiningPause']=True
   worker.identity=lambda:None;worker.engine=object()
   def local_open(path,*args,**kwargs):return open(Path(root)/'lock' if path=='/run/dashnet-managed.lock' else path,*args,**kwargs)
   def commands(args,**kwargs):
    if args[:2]==['systemctl','stop'] and args[-1].endswith('.timer'):return b''
    return run(args,**kwargs)
   with patch.object(w,'open',local_open,create=True),patch.object(w,'run',commands),patch.object(w.time,'sleep'):
    for action in ['mining_pause','mining_status','mining_renew','mining_resume']:
     worker.q['action']=action;worker.execute()
   self.assertTrue(state['active']);self.assertFalse(worker.read('mining-pause.json')['paused'])
