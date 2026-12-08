%% Copyright 2026 The obeam Authors. All rights reserved.
%% Use of this source code is governed by a BSD-style
%% license that can be found in the LICENSE file.

%% refuse: what the VM does not have, for TestRefusals, which holds the
%% packer's messages to the lines they name.
-module(refuse).
-export([main/0]).

main() ->
    T = ets:new(t, [set]),
    put_one(T),
    io:format("~p~n", [ets:lookup(T, a)]).

put_one(T) ->
    ets:insert(T, {a, 1}).
