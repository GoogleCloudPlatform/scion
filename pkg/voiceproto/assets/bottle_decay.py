import math,random,wave,struct
r=random.Random(456)
sr=24000
n=32640
p=a=b=air=low=wobble=0.
samples=[]
for i in range(n):
 t=i/sr
 noise=r.gauss(0,1)
 air+=.34*(noise-air)
 low+=.08*(air-low)
 wobble+=.003*(noise-wobble)
 f=388-21*math.exp(-t/.04)-12*(1-math.exp(-t*t/.30))+15*wobble+1.6*math.sin(t*33)
 p+=2*math.pi*f/sr
 z=2*.993*math.cos(2*math.pi*f/sr)*a-.993**2*b+.009*noise
 b,a=a,z
 breath=(1-math.exp(-t/.014))*math.exp(-t*4.6)
 env=(1-math.exp(-t/.045))*math.exp(-t*3.35)
 fade=.5-.5*math.cos(math.pi*min(1,(1.36-t)/.57))
 samples.append(fade*(env*((1+.5*wobble)*math.sin(p)+.067*math.sin(2*p+.3)+.023*math.sin(3*p))+breath*(.36*z+.18*(air-low))))
scale=10000/max(map(abs,samples))
x=[round(scale*v) for v in samples]
assert len(x)==32640 and x[0]==x[-1]==0
with wave.open('bottle-1360ms.wav','wb') as out:
 out.setparams((1,2,sr,0,'NONE',''))
 out.writeframes(struct.pack('<%dh'%n,*x))
