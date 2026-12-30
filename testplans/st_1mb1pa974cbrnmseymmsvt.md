# Test plan: st_1mb1pa974cbrnmseymmsvt

Race-free reconfiguration: TestSetLifecycleReconfiguresRunningManager under -race, concurrently calling SetLifecycle and checkLifecycle, and asserting the new IdleStop takes effect on the next check (enable, disable, and after the concurrent phase).

```sh produces=out.log inputs=multiplex/lifecycle.go,multiplex/lifecycle_test.go,multiplex/manager.go
go test -race -run '^TestSetLifecycleReconfiguresRunningManager$' -count=1 -v ./multiplex/ > "$OUT/out.log" 2>&1
```
